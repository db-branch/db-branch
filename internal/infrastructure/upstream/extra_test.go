package upstream_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/catalog"
	"github.com/db-branch/db-branch/internal/infrastructure/upstream"
)

func TestConstructors_既定クライアントを生成する(t *testing.T) {
	p, err := upstream.NewPGDGClient(nil, []string{"17", "18", "19"})
	if err != nil || p == nil {
		t.Fatalf("NewPGDGClient: %v", err)
	}
	m, err := upstream.NewMySQLClient(nil, t.TempDir())
	if err != nil || m == nil {
		t.Fatalf("NewMySQLClient: %v", err)
	}
	if upstream.SupportsMySQLVersion("bad") || upstream.SupportsMySQLVersion("9.bad") {
		t.Error("expected invalid MySQL version rejected")
	}
	if !upstream.SupportsMySQLVersion("9.0.1") || !upstream.SupportedMySQLSeriesMatch("9.x") || upstream.SupportedMySQLSeriesMatch("7") {
		t.Error("unexpected MySQL series support result")
	}
	if !upstream.MySQLSeriesMatch("9.6.0", "9") || upstream.MySQLSeriesMatch("8.4.13", "9") {
		t.Error("unexpected MySQLSeriesMatch result")
	}
}

func TestPGDG_Bzip2と異常系およびDebianバージョン境界(t *testing.T) {
	if _, err := exec.LookPath("bzip2"); err == nil {
		now := time.Now().UTC().Truncate(time.Second)
		ent, fpr := generateTestEntity(t, "pgdg-bz", now.Add(-time.Hour), 0)
		deb := []byte("bz-deb")
		pkgs := pkgStanza("postgresql-17", "17.1-1.pgdg24.04+1", "pool/main/p/postgresql-17/postgresql-17_17.1_amd64.deb", deb) +
			pkgStanza("postgresql-client-17", "17.1-1.pgdg24.04+1", "pool/main/p/postgresql-17/postgresql-client-17_17.1_amd64.deb", deb)
		cmd := exec.Command("bzip2", "-c")
		cmd.Stdin = strings.NewReader(pkgs)
		var bzOut bytes.Buffer
		cmd.Stdout = &bzOut
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
		bzBytes := bzOut.Bytes()
		inRel := makeInRelease(t, ent, "noble-pgdg-archive", map[string][]byte{
			"main/binary-amd64/Packages.bz2": bzBytes,
		})
		// Primary has InRelease without libpq5, archive has Packages.bz2
		primInRel := makeInRelease(t, ent, "noble-pgdg", map[string][]byte{
			"main/binary-amd64/Packages": []byte(" "),
		})
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/dists/noble-pgdg/InRelease":
				_, _ = w.Write(primInRel)
			case "/dists/noble-pgdg/main/binary-amd64/Packages":
				_, _ = w.Write([]byte(" "))
			case "/dists/noble-pgdg-archive/InRelease":
				_, _ = w.Write(inRel)
			case "/dists/noble-pgdg-archive/main/binary-amd64/Packages.bz2":
				_, _ = w.Write(bzBytes)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		c := &upstream.PGDGClient{
			PrimaryBase: srv.URL, ArchiveBase: srv.URL, HTTP: srv.Client(),
			Keyring: openpgp.EntityList{ent}, Fingerprints: []string{fpr},
			SupportedMajors: []string{"17", "18", "19"},
		}
		// Missing libpq5 -> ErrRuntimeNotFound
		if _, err := c.Resolve(context.Background(), domain.RuntimeRef{Engine: domain.Postgres, Version: "17.1"}, "amd64/ubuntu-24.04"); !errors.Is(err, domain.ErrRuntimeNotFound) {
			t.Errorf("missing libpq5 err = %v", err)
		}
	}

	// Empty distro & unknown major on AvailableVersions
	c := &upstream.PGDGClient{SupportedMajors: []string{"17", "18", "19"}}
	if _, err := c.Resolve(context.Background(), domain.RuntimeRef{Engine: domain.Postgres, Version: "17.1"}, "amd64"); !errors.Is(err, domain.ErrUnsupportedDistro) {
		t.Errorf("empty distro err = %v", err)
	}
	if _, err := c.Resolve(context.Background(), domain.RuntimeRef{Engine: domain.MySQL, Version: "8.4.13"}, "amd64/ubuntu-24.04"); !errors.Is(err, domain.ErrRuntimeNotFound) {
		t.Errorf("wrong engine err = %v", err)
	}
	if _, err := c.AvailableVersions(context.Background(), "", "amd64", "fedora-40"); !errors.Is(err, domain.ErrUnsupportedDistro) {
		t.Errorf("unknown distro avail err = %v", err)
	}

	// Debian policy version tie-breakers
	if upstream.CompareDebVersions("1.0a", "1.0b") != -1 || upstream.CompareDebVersions("1.0b", "1.0a") != 1 {
		t.Error("CompareDebVersions alpha ordering failed")
	}
	if upstream.CompareDebVersions("1.0-1", "1.0-2") != -1 || upstream.CompareDebVersions("1.0-2", "1.0-1") != 1 {
		t.Error("CompareDebVersions revision ordering failed")
	}
	if upstream.CompareDebVersions("1:1.0", "2:1.0") != -1 || upstream.CompareDebVersions("18.1", "18.10") != -1 {
		t.Error("CompareDebVersions epoch/digit length ordering failed")
	}
}

func TestMySQL_ダウンロードMD5不一致やシグネチャフォールバックやglibc優先度(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	ent, fpr := generateTestEntity(t, "mysql-ex", now.Add(-time.Hour), 0)

	tar228 := []byte("tar-228-xz")
	sig228 := detachSignArmoredTest(t, ent, tar228, now)
	tar217 := []byte("tar-217-xz")
	sig217 := detachSignArmoredTest(t, ent, tar217, now)

	htmlBoth := `<table>
		<tr><td>(mysql-8.0.40-linux-glibc2.17-x86_64-minimal.tar.xz)</td><td>MD5: <code class="md5">` + md5Hex(tar217) + `</code></td></tr>
		<tr><td>(mysql-8.0.40-linux-glibc2.28-x86_64-minimal.tar.xz)</td><td>MD5: <code class="md5">` + md5Hex(tar228) + `</code></td></tr>
	</table>`
	htmlBadMD5 := `<table>
		<tr><td>(mysql-8.0.41-linux-glibc2.17-x86_64-minimal.tar.xz)</td><td>MD5: <code class="md5">00000000000000000000000000000000</code></td></tr>
	</table>`

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/downloads/mysql/":
			_, _ = w.Write([]byte(`<select id="version"></select>`))
		case "/archives/community/":
			switch r.URL.Query().Get("version") {
			case "":
				_, _ = w.Write([]byte(`<select id="version"><option value="8.0.40">8.0.40</option><option value="8.0.41">8.0.41</option></select>`))
			case "8.0.40":
				_, _ = w.Write([]byte(htmlBoth))
			case "8.0.41":
				_, _ = w.Write([]byte(htmlBadMD5))
			}
		case "/archives/mysql-8.0/mysql-8.0.40-linux-glibc2.28-x86_64-minimal.tar.xz":
			_, _ = w.Write(tar228)
		case "/archives/mysql-8.0/mysql-8.0.40-linux-glibc2.28-x86_64-minimal.tar.xz.asc":
			_, _ = w.Write(sig228)
		case "/archives/mysql-8.0/mysql-8.0.40-linux-glibc2.17-x86_64-minimal.tar.xz":
			_, _ = w.Write(tar217)
		case "/archives/mysql-8.0/mysql-8.0.40-linux-glibc2.17-x86_64-minimal.tar.xz.asc":
			_, _ = w.Write(sig217)
		case "/archives/mysql-8.0/mysql-8.0.41-linux-glibc2.17-x86_64-minimal.tar.xz":
			_, _ = w.Write(tar217)
		case "/archives/mysql-8.0/mysql-8.0.41-linux-glibc2.17-x86_64-minimal.tar.xz.asc":
			_, _ = w.Write(sig217)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := &upstream.MySQLClient{
		DownloadsBase: srv.URL + "/downloads/mysql",
		ArchivesBase:  srv.URL + "/archives/community",
		CDNBase:       srv.URL,
		HTTP:          srv.Client(),
		Keyring:       openpgp.EntityList{ent},
		Fingerprints:  []string{fpr},
		CacheDir:      t.TempDir(),
	}

	ctx := context.Background()
	// Host glibc 2.39 -> picks glibc2.28 over 2.17 (both minimal)
	a1, err := c.Resolve(ctx, domain.RuntimeRef{Engine: domain.MySQL, Version: "8.0.40"}, "amd64", "2.39")
	if err != nil || !strings.Contains(a1[0].URL, "glibc2.28") {
		t.Fatalf("glibc 2.39 pick = %+v %v", a1, err)
	}
	// Host glibc 2.20 -> picks glibc2.17 (compatible) over 2.28 (too new)
	a2, err := c.Resolve(ctx, domain.RuntimeRef{Engine: domain.MySQL, Version: "8.0.40"}, "amd64", "2.20")
	if err != nil || !strings.Contains(a2[0].URL, "glibc2.17") {
		t.Fatalf("glibc 2.20 pick = %+v %v", a2, err)
	}
	// MD5 mismatch fails with ErrDownloadFailed
	if _, err := c.Resolve(ctx, domain.RuntimeRef{Engine: domain.MySQL, Version: "8.0.41"}, "amd64", "2.39"); !errors.Is(err, domain.ErrDownloadFailed) {
		t.Errorf("MD5 mismatch err = %v, want ErrDownloadFailed", err)
	}
	// Unsupported arch/series checks
	if _, err := c.AvailableVersions(ctx, "7.0"); !errors.Is(err, domain.ErrRuntimeNotFound) {
		t.Errorf("series 7.0 err = %v", err)
	}
	if _, err := c.Resolve(ctx, domain.RuntimeRef{Engine: domain.MySQL, Version: "8.0.40"}, "riscv64", ""); !errors.Is(err, domain.ErrUnsupportedArch) {
		t.Errorf("riscv64 err = %v", err)
	}
	if _, err := c.Resolve(ctx, domain.RuntimeRef{Engine: domain.Postgres, Version: "18.0"}, "amd64", ""); !errors.Is(err, domain.ErrRuntimeNotFound) {
		t.Errorf("wrong engine err = %v", err)
	}
}

func TestCatalog_AvailableとPeerResolveとその他エンジン(t *testing.T) {
	emb, _ := catalog.Default()
	peerCalled := false
	cat := &upstream.Catalog{
		Embedded: emb,
		PeerResolve: func(_ context.Context, ref domain.RuntimeRef, platform string) ([]domain.Artifact, error) {
			peerCalled = true
			return []domain.Artifact{{URL: "https://cdn.mysql.com/x.tar.xz", SHA256: strings.Repeat("b", 64), Size: 1, Ref: ref, Arch: platform}}, nil
		},
	}

	avail := cat.Available(domain.MySQL, "amd64")
	if len(avail) == 0 {
		t.Fatal("expected embedded MySQL versions")
	}
	arts, err := cat.Resolve(context.Background(), domain.RuntimeRef{Engine: domain.MySQL, Version: "8.0.39"}, "amd64")
	if err != nil || !peerCalled || len(arts) != 1 {
		t.Fatalf("PeerResolve = %+v err=%v called=%v", arts, err, peerCalled)
	}
	if rep := cat.AvailableReport(context.Background(), domain.Engine("clickhouse"), "", []string{"amd64"}); len(rep.Items) != 0 {
		t.Errorf("unknown engine rep = %+v", rep)
	}
	if _, err := cat.Lookup(domain.RuntimeRef{Engine: domain.Postgres, Version: "18.0"}, "amd64/ubuntu-22.04"); !errors.Is(err, domain.ErrRuntimeNotFound) {
		t.Errorf("Lookup missing = %v", err)
	}
	// Resolve with nil clients and unknown engine
	nilCat := &upstream.Catalog{}
	if _, err := nilCat.Resolve(context.Background(), domain.RuntimeRef{Engine: domain.Engine("clickhouse"), Version: "1.0"}, "amd64"); !errors.Is(err, domain.ErrRuntimeNotFound) {
		t.Errorf("Resolve unknown engine = %v", err)
	}
	if _, err := nilCat.Resolve(context.Background(), domain.RuntimeRef{Engine: domain.MySQL, Version: "8.4.13"}, "amd64"); !errors.Is(err, domain.ErrRuntimeNotFound) {
		t.Errorf("nil MySQL = %v", err)
	}
	if _, err := nilCat.Resolve(context.Background(), domain.RuntimeRef{Engine: domain.Postgres, Version: "18.7"}, "amd64/ubuntu-24.04"); !errors.Is(err, domain.ErrRuntimeNotFound) {
		t.Errorf("nil PGDG = %v", err)
	}
	if _, err := nilCat.Lookup(domain.RuntimeRef{Engine: domain.MySQL, Version: "8.4.13"}, "amd64"); !errors.Is(err, domain.ErrRuntimeNotFound) {
		t.Errorf("nil Embedded Lookup = %v", err)
	}
}

type fakeEmbCatalog struct {
	refs []domain.RuntimeRef
}

func (f fakeEmbCatalog) Lookup(ref domain.RuntimeRef, arch string) ([]domain.Artifact, error) {
	return nil, domain.ErrRuntimeNotFound
}

func (f fakeEmbCatalog) Available(engine domain.Engine, arch string) []domain.RuntimeRef {
	var out []domain.RuntimeRef
	for _, r := range f.refs {
		if r.Engine == engine {
			out = append(out, r)
		}
	}
	return out
}

func TestCatalog_組み込み単独エンジンと26_04単独とarm64境界(t *testing.T) {
	emb, _ := catalog.Default()
	now := time.Now().UTC().Truncate(time.Second)
	ent, fpr := generateTestEntity(t, "pgdg-solo", now.Add(-time.Hour), 0)

	dummy := []byte("deb")
	noblePkgs := pkgStanza("postgresql-18", "18.0-1.pgdg24.04+1", "pool/main/p/postgresql-18/postgresql-18_18.0.deb", dummy) +
		pkgStanza("postgresql-client-18", "18.0-1.pgdg24.04+1", "pool/main/p/postgresql-18/postgresql-client-18_18.0.deb", dummy) +
		pkgStanza("libpq5", "19.0-2.pgdg24.04+1", "pool/main/p/postgresql-19/libpq5_19.0.deb", dummy)
	nobleGZ := gzipBytes(t, []byte(noblePkgs))
	nobleInRel := makeInRelease(t, ent, "noble-pgdg", map[string][]byte{"main/binary-amd64/Packages.gz": nobleGZ})

	resolutePkgs := pkgStanza("postgresql-18", "18.2-1.pgdg26.04+1", "pool/main/p/postgresql-18/postgresql-18_18.2.deb", dummy) +
		pkgStanza("postgresql-client-18", "18.2-1.pgdg26.04+1", "pool/main/p/postgresql-18/postgresql-client-18_18.2.deb", dummy) +
		pkgStanza("libpq5", "19.0-2.pgdg26.04+1", "pool/main/p/postgresql-19/libpq5_19.0.deb", dummy)
	resoluteGZ := gzipBytes(t, []byte(resolutePkgs))
	resoluteInRel := makeInRelease(t, ent, "resolute-pgdg", map[string][]byte{"main/binary-amd64/Packages.gz": resoluteGZ})

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/dists/noble-pgdg/InRelease":
			_, _ = w.Write(nobleInRel)
		case "/dists/noble-pgdg/main/binary-amd64/Packages.gz":
			_, _ = w.Write(nobleGZ)
		case "/dists/resolute-pgdg/InRelease":
			_, _ = w.Write(resoluteInRel)
		case "/dists/resolute-pgdg/main/binary-amd64/Packages.gz":
			_, _ = w.Write(resoluteGZ)
		case "/downloads/mysql/":
			_, _ = w.Write([]byte(`<select id="version"><option value="9.6">9.6.0</option></select>`))
		case "/archives/community/":
			_, _ = w.Write([]byte(`<select id="version"><option value="8.0.25">8.0.25</option><option value="8.0.35">8.0.35</option></select>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cat := &upstream.Catalog{
		Embedded: emb,
		PGDG: &upstream.PGDGClient{
			PrimaryBase: srv.URL, ArchiveBase: srv.URL, HTTP: srv.Client(),
			Keyring: openpgp.EntityList{ent}, Fingerprints: []string{fpr},
			SupportedMajors: []string{"17", "18", "19"},
		},
		MySQL: &upstream.MySQLClient{
			DownloadsBase: srv.URL + "/downloads/mysql", ArchivesBase: srv.URL + "/archives/community",
			HTTP: srv.Client(), CacheDir: t.TempDir(),
		},
	}

	ctx := context.Background()
	// Solo ubuntu-26.04 cluster still sees 18.0 marked incompatible via noble reference
	rep26 := cat.AvailableReport(ctx, domain.Postgres, "18", []string{"amd64/ubuntu-26.04"})
	found180 := false
	for _, it := range rep26.Items {
		if it.Runtime == "postgres@18.0" && !it.Compatible && strings.Contains(it.Reason, "18.2") {
			found180 = true
		}
	}
	if !found180 {
		t.Errorf("expected postgres@18.0 marked incompatible on 26.04, got %+v", rep26.Items)
	}

	// Empty distro in platform
	repEmpty := cat.AvailableReport(ctx, domain.Postgres, "", []string{"amd64"})
	for _, it := range repEmpty.Items {
		if it.Compatible {
			t.Errorf("expected incompatible on empty distro, got %+v", it)
		}
	}

	// MySQL arm64 cutoff at 8.0.31 (8.0.25 incompatible, 8.0.35 & 9.6.0 compatible)
	repMy := cat.AvailableReport(ctx, domain.MySQL, "", []string{"arm64/ubuntu-24.04"})
	byRT := map[string]domain.AvailableRuntime{}
	for _, it := range repMy.Items {
		byRT[it.Runtime] = it
	}
	if byRT["mysql@8.0.25"].Compatible || !byRT["mysql@8.0.35"].Compatible || !byRT["mysql@9.6.0"].Compatible {
		t.Errorf("arm64 compat unexpected: 8.0.25=%+v 8.0.35=%+v 9.6.0=%+v", byRT["mysql@8.0.25"], byRT["mysql@8.0.35"], byRT["mysql@9.6.0"])
	}

	// embeddedOnlyReport for non-mysql/postgres engine
	customCat := &upstream.Catalog{
		Embedded: fakeEmbCatalog{refs: []domain.RuntimeRef{
			{Engine: "clickhouse", Version: "26.3.1"},
			{Engine: "clickhouse", Version: "25.8.1"},
		}},
	}
	chRep := customCat.AvailableReport(ctx, "clickhouse", "26.3", []string{"amd64"})
	if len(chRep.Items) != 1 || chRep.Items[0].Version != "26.3.1" {
		t.Errorf("embeddedOnlyReport = %+v", chRep.Items)
	}
}

func TestHTTPエラーと破損データのハンドリング(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	ent, fpr := generateTestEntity(t, "err-test", now.Add(-time.Hour), 0)

	corruptInRel := makeInRelease(t, ent, "noble-pgdg", map[string][]byte{
		"main/binary-amd64/Packages.gz": []byte("not-gzip"),
	})
	missingEntryInRel := makeInRelease(t, ent, "noble-pgdg", map[string][]byte{
		"main/binary-arm64/Packages.gz": []byte("x"),
	})
	badSizeInRel := clearsignTestMessage(t, ent, []byte("Origin: x\nSHA256:\n "+strings.Repeat("a", 64)+" 999 main/binary-amd64/Packages\n"), now)

	pgMode := "500_inrel"
	pgSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/dists/noble-pgdg/InRelease":
			switch pgMode {
			case "500_inrel":
				w.WriteHeader(http.StatusInternalServerError)
			case "missing_entry":
				_, _ = w.Write(missingEntryInRel)
			case "bad_size":
				_, _ = w.Write(badSizeInRel)
			case "corrupt_gz":
				_, _ = w.Write(corruptInRel)
			case "500_pkgs":
				_, _ = w.Write(corruptInRel)
			}
		case "/dists/noble-pgdg/main/binary-amd64/Packages":
			_, _ = w.Write([]byte("short"))
		case "/dists/noble-pgdg/main/binary-amd64/Packages.gz":
			if pgMode == "500_pkgs" {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte("not-gzip"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer pgSrv.Close()

	for _, tc := range []struct {
		mode string
		want error
	}{
		{"500_inrel", domain.ErrUpstreamUnreachable},
		{"missing_entry", domain.ErrSignatureInvalid},
		{"bad_size", domain.ErrSignatureInvalid},
		{"500_pkgs", domain.ErrUpstreamUnreachable},
		{"corrupt_gz", domain.ErrDownloadFailed},
	} {
		pgMode = tc.mode
		c := &upstream.PGDGClient{
			PrimaryBase: pgSrv.URL, ArchiveBase: pgSrv.URL, HTTP: pgSrv.Client(),
			Keyring: openpgp.EntityList{ent}, Fingerprints: []string{fpr},
			SupportedMajors: []string{"18"},
		}
		if _, err := c.Resolve(context.Background(), domain.RuntimeRef{Engine: domain.Postgres, Version: "18.2"}, "amd64/ubuntu-24.04"); !errors.Is(err, tc.want) {
			t.Errorf("PGDG mode %s: err = %v, want %v", tc.mode, err, tc.want)
		}
	}

	// MySQL HTTP 500, truncated download, missing .asc
	myMode := "500_tar"
	sig := detachSignArmoredTest(t, ent, []byte("hello"), now)
	mySrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/downloads/mysql/":
			if myMode == "500_html" {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(`<select id="version"></select>`))
		case "/archives/community/":
			if myMode == "500_html" {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			if r.URL.Query().Get("version") == "" {
				_, _ = w.Write([]byte(`<select id="version"><option value="8.0.40">8.0.40</option></select>`))
				return
			}
			_, _ = w.Write([]byte(`(mysql-8.0.40-linux-glibc2.17-x86_64-minimal.tar.xz)`))
		case "/archives/mysql-8.0/mysql-8.0.40-linux-glibc2.17-x86_64-minimal.tar.xz.asc":
			if myMode == "404_asc" {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(sig)
		case "/archives/mysql-8.0/mysql-8.0.40-linux-glibc2.17-x86_64-minimal.tar.xz":
			if myMode == "500_tar" {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Length", "100")
			_, _ = w.Write([]byte("short"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mySrv.Close()

	for _, tc := range []struct {
		mode string
		want error
	}{
		{"404_asc", domain.ErrSignatureInvalid},
		{"500_tar", domain.ErrDownloadFailed},
		{"truncated", domain.ErrDownloadFailed},
		{"500_html", domain.ErrUpstreamUnreachable},
	} {
		myMode = tc.mode
		mc := &upstream.MySQLClient{
			DownloadsBase: mySrv.URL + "/downloads/mysql",
			ArchivesBase:  mySrv.URL + "/archives/community",
			CDNBase:       mySrv.URL,
			HTTP:          mySrv.Client(),
			Keyring:       openpgp.EntityList{ent},
			Fingerprints:  []string{fpr},
			CacheDir:      t.TempDir(),
		}
		if _, err := mc.Resolve(context.Background(), domain.RuntimeRef{Engine: domain.MySQL, Version: "8.0.40"}, "amd64", ""); !errors.Is(err, tc.want) {
			t.Errorf("MySQL mode %s: err = %v, want %v", tc.mode, err, tc.want)
		}
	}

	// Non-https CDN/downloads URL refusal + signature URL unreachable fallback
	nonHTTPSSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/downloads/mysql/":
			_, _ = w.Write([]byte(`<select id="version"></select>`))
		case "/archives/community/":
			if r.URL.Query().Get("version") == "" {
				_, _ = w.Write([]byte(`<select id="version"><option value="8.0.40">8.0.40</option></select>`))
				return
			}
			_, _ = w.Write([]byte(`(mysql-8.0.40-linux-glibc2.17-x86_64-minimal.tar.xz)`))
		}
	}))
	defer nonHTTPSSrv.Close()
	badCDN := &upstream.MySQLClient{
		DownloadsBase: nonHTTPSSrv.URL + "/downloads/mysql",
		ArchivesBase:  nonHTTPSSrv.URL + "/archives/community",
		CDNBase:       "http://insecure.example.test",
		HTTP:          nonHTTPSSrv.Client(),
		Keyring:       openpgp.EntityList{ent},
		Fingerprints:  []string{fpr},
		CacheDir:      t.TempDir(),
	}
	if _, err := badCDN.Resolve(context.Background(), domain.RuntimeRef{Engine: domain.MySQL, Version: "8.0.40"}, "amd64", ""); !errors.Is(err, domain.ErrDownloadFailed) {
		t.Errorf("non-https CDN err = %v", err)
	}

	// Signature URL pointing to unreachable host triggers fallback/error
	badSigClient := &upstream.MySQLClient{
		DownloadsBase: "http://insecure.example.test",
		ArchivesBase:  "http://insecure.example.test",
		HTTP:          nonHTTPSSrv.Client(),
	}
	if _, err := badSigClient.AvailableVersions(context.Background(), ""); err == nil {
		t.Error("expected error for non-https URLs")
	}

	// Additional branch paths: PGDG 9.x major format, supported series helpers, postgresReport airgap fallback
	if upstream.SupportedMySQLSeriesMatch("9") != true || upstream.SupportedMySQLSeriesMatch("8") != true || upstream.SupportedMySQLSeriesMatch("4") != false {
		t.Error("SupportedMySQLSeriesMatch single-digit check failed")
	}
	emb, _ := catalog.Default()
	deadSrv := httptest.NewTLSServer(http.NotFoundHandler())
	deadURL := deadSrv.URL
	deadSrv.Close()
	pgCat := &upstream.Catalog{
		Embedded: emb,
		PGDG: &upstream.PGDGClient{
			PrimaryBase: deadURL, ArchiveBase: deadURL, HTTP: deadSrv.Client(),
			SupportedMajors: []string{"17", "18", "19"},
		},
	}
	pgAirgap := pgCat.AvailableReport(context.Background(), domain.Postgres, "", []string{"amd64/ubuntu-24.04", "arm64/ubuntu-26.04"})
	if len(pgAirgap.Items) == 0 || len(pgAirgap.UpstreamErrors) == 0 {
		t.Errorf("pgAirgap = %+v", pgAirgap)
	}
	// Unsupported major in PGDG AvailableVersions
	if _, err := pgCat.PGDG.AvailableVersions(context.Background(), "15", "amd64", "ubuntu-24.04"); !errors.Is(err, domain.ErrRuntimeNotFound) {
		t.Errorf("unsupported PG major in AvailableVersions = %v", err)
	}
	// Legacy 9.6 PG version in PGDG Resolve hits pgMajorOf 9.6 path
	if _, err := pgCat.PGDG.Resolve(context.Background(), domain.RuntimeRef{Engine: domain.Postgres, Version: "9.6.1"}, "amd64/ubuntu-24.04"); !errors.Is(err, domain.ErrRuntimeNotFound) {
		t.Errorf("legacy 9.6.1 err = %v", err)
	}

	// Multi-engine sortAvailable + full sigURL + unreachable sig fallback + tarball download error
	mixedItems := catMixedEngines(t)
	if len(mixedItems) < 2 || mixedItems[0].Engine != "mysql" || mixedItems[len(mixedItems)-1].Engine != "postgres" {
		t.Errorf("sortAvailable order = %+v", mixedItems)
	}

	// Empty SupportedMajors in PGDGClient allows any major; unreachable sigURL falls back to .asc
	sigHit := false
	fbSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/downloads/mysql/":
			_, _ = w.Write([]byte(`<select id="version"></select>`))
		case "/archives/community/":
			if r.URL.Query().Get("version") == "" {
				_, _ = w.Write([]byte(`<select id="version"><option value="8.0.40">8.0.40</option></select>`))
				return
			}
			// Full https signature URL pointing to dead host, triggers fallback to CDNBase/...tar.xz.asc
			_, _ = w.Write([]byte(`(mysql-8.0.40-linux-glibc2.17-x86_64-minimal.tar.xz) <a class="signature" href="` + deadURL + `/sig.asc">sig</a>`))
		case "/archives/mysql-8.0/mysql-8.0.40-linux-glibc2.17-x86_64-minimal.tar.xz.asc":
			sigHit = true
			_, _ = w.Write(sig)
		case "/archives/mysql-8.0/mysql-8.0.40-linux-glibc2.17-x86_64-minimal.tar.xz":
			_, _ = w.Write([]byte("hello"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer fbSrv.Close()
	fbClient := &upstream.MySQLClient{
		DownloadsBase: fbSrv.URL + "/downloads/mysql",
		ArchivesBase:  fbSrv.URL + "/archives/community",
		CDNBase:       fbSrv.URL,
		HTTP:          fbSrv.Client(),
		Keyring:       openpgp.EntityList{ent},
		Fingerprints:  []string{fpr},
		CacheDir:      t.TempDir(),
	}
	if _, err := fbClient.Resolve(context.Background(), domain.RuntimeRef{Engine: domain.MySQL, Version: "8.0.40"}, "amd64", ""); err != nil || !sigHit {
		t.Fatalf("fallback .asc resolve = %v sigHit=%v", err, sigHit)
	}

	// Tarball dial error after valid .asc
	tarDeadClient := &upstream.MySQLClient{
		DownloadsBase: fbSrv.URL + "/downloads/mysql",
		ArchivesBase:  fbSrv.URL + "/archives/community",
		CDNBase:       deadURL,
		HTTP:          fbSrv.Client(),
		Keyring:       openpgp.EntityList{ent},
		Fingerprints:  []string{fpr},
		CacheDir:      t.TempDir(),
	}
	// Make fbSrv serve signature for deadURL fallback or unreachable sig
	if _, err := tarDeadClient.Resolve(context.Background(), domain.RuntimeRef{Engine: domain.MySQL, Version: "8.0.40"}, "amd64", ""); err == nil {
		t.Error("expected error when CDN host unreachable")
	}

	// VerifyDetachedArmored with empty/no-sig-packet armor
	if _, err := upstream.VerifyDetachedArmored(openpgp.EntityList{ent}, []string{fpr}, strings.NewReader("x"), []byte("-----BEGIN PGP SIGNATURE-----\n\n=AAAA\n-----END PGP SIGNATURE-----")); !errors.Is(err, domain.ErrSignatureInvalid) {
		t.Errorf("empty sig packet err = %v", err)
	}

	// Rank .tar.xz over .tar.gz, empty CacheDir error, and nil Now/HTTP defaults
	xz := []byte("tar-xz")
	sigXZ := detachSignArmoredTest(t, ent, xz, now)
	gz := []byte("tar-gz")
	sigGZ := detachSignArmoredTest(t, ent, gz, now)
	rankSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/downloads/mysql/":
			_, _ = w.Write([]byte(`<select id="version"></select>`))
		case "/archives/community/":
			if r.URL.Query().Get("version") == "" {
				_, _ = w.Write([]byte(`<select id="version"><option value="8.0.40">8.0.40</option></select>`))
				return
			}
			_, _ = w.Write([]byte(`(mysql-8.0.40-linux-glibc2.17-x86_64.tar.gz) (mysql-8.0.40-linux-glibc2.17-x86_64.tar.xz)`))
		case "/archives/mysql-8.0/mysql-8.0.40-linux-glibc2.17-x86_64.tar.xz":
			_, _ = w.Write(xz)
		case "/archives/mysql-8.0/mysql-8.0.40-linux-glibc2.17-x86_64.tar.xz.asc":
			_, _ = w.Write(sigXZ)
		case "/archives/mysql-8.0/mysql-8.0.40-linux-glibc2.17-x86_64.tar.gz":
			_, _ = w.Write(gz)
		case "/archives/mysql-8.0/mysql-8.0.40-linux-glibc2.17-x86_64.tar.gz.asc":
			_, _ = w.Write(sigGZ)
		default:
			http.NotFound(w, r)
		}
	}))
	defer rankSrv.Close()
	rankClient := &upstream.MySQLClient{
		DownloadsBase: rankSrv.URL + "/downloads/mysql",
		ArchivesBase:  rankSrv.URL + "/archives/community",
		CDNBase:       rankSrv.URL,
		HTTP:          rankSrv.Client(),
		Keyring:       openpgp.EntityList{ent},
		Fingerprints:  []string{fpr},
		CacheDir:      t.TempDir(),
	}
	if a, err := rankClient.Resolve(context.Background(), domain.RuntimeRef{Engine: domain.MySQL, Version: "8.0.40"}, "amd64", ""); err != nil || !strings.HasSuffix(a[0].URL, ".tar.xz") {
		t.Errorf("expected .tar.xz over .tar.gz, got %+v %v", a, err)
	}
	// CacheDir pointing to a regular file fails MkdirAll
	fileAsDir := rankClient.CacheDir + "/notadir"
	if err := writeDummyFile(fileAsDir); err == nil {
		rankClient.CacheDir = fileAsDir
		if _, err := rankClient.Resolve(context.Background(), domain.RuntimeRef{Engine: domain.MySQL, Version: "8.0.40"}, "amd64", ""); err == nil {
			t.Error("expected error when CacheDir is a file")
		}
	}

	// Default nil HTTP/Now/SupportedMajors branches (without external network: non-https fails locally)
	defPG := &upstream.PGDGClient{PrimaryBase: "://bad", ArchiveBase: "://bad"}
	if _, err := defPG.AvailableVersions(context.Background(), "18", "amd64", "ubuntu-24.04"); err == nil {
		t.Error("expected URL error")
	}
	defMy := &upstream.MySQLClient{DownloadsBase: "http://invalid", ArchivesBase: "http://invalid"}
	if _, err := defMy.AvailableVersions(context.Background(), ""); err == nil {
		t.Error("expected URL error")
	}

	// Catalog sortAvailable with mixed engines + embeddedOnlyReport with empty platforms
	if r := (&upstream.Catalog{}).AvailableReport(context.Background(), domain.Engine("custom"), "", nil); len(r.Items) != 0 {
		t.Errorf("empty platforms rep = %+v", r)
	}
	if a := (&upstream.Catalog{Embedded: fakeEmbCatalog{refs: []domain.RuntimeRef{{Engine: "custom", Version: "1.0"}}}}).Available(domain.Engine("custom"), "amd64"); len(a) != 1 {
		t.Errorf("custom Available = %+v", a)
	}

	// Non-https tarball URL in downloadAndVerify & non-https sigURL in fetchSignature
	nonHTTPSRelSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/downloads/mysql/":
			_, _ = w.Write([]byte(`<select id="version"></select>`))
		case "/archives/community/":
			if r.URL.Query().Get("version") == "" {
				_, _ = w.Write([]byte(`<select id="version"><option value="8.0.40">8.0.40</option></select>`))
				return
			}
			_, _ = w.Write([]byte(`(mysql-8.0.40-linux-glibc2.17-x86_64-minimal.tar.xz) <a class="signature" href="http://insecure.test/sig.asc">sig</a>`))
		case "/archives/mysql-8.0/mysql-8.0.40-linux-glibc2.17-x86_64-minimal.tar.xz.asc":
			_, _ = w.Write(sig)
		case "/archives/mysql-8.0/mysql-8.0.40-linux-glibc2.17-x86_64-minimal.tar.xz":
			// Hijack connection mid-body to trigger io.Copy error
			w.Header().Set("Content-Length", "10000")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("partial"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			if hj, ok := w.(http.Hijacker); ok {
				conn, _, _ := hj.Hijack()
				if conn != nil {
					_ = conn.Close()
				}
			}
		}
	}))
	defer nonHTTPSRelSrv.Close()
	brokenStreamClient := &upstream.MySQLClient{
		DownloadsBase: nonHTTPSRelSrv.URL + "/downloads/mysql",
		ArchivesBase:  nonHTTPSRelSrv.URL + "/archives/community",
		CDNBase:       nonHTTPSRelSrv.URL,
		HTTP:          nonHTTPSRelSrv.Client(),
		Keyring:       openpgp.EntityList{ent},
		Fingerprints:  []string{fpr},
		CacheDir:      t.TempDir(),
	}
	if _, err := brokenStreamClient.Resolve(context.Background(), domain.RuntimeRef{Engine: domain.MySQL, Version: "8.0.40"}, "amd64", ""); !errors.Is(err, domain.ErrDownloadFailed) {
		t.Errorf("broken stream err = %v", err)
	}

	// Test loadPinnedKeyring error paths via exported helper or VerifyClearsigned edge cases
	if _, _, err := upstream.VerifyClearsigned(openpgp.EntityList{ent}, []string{fpr}, []byte("-----BEGIN PGP SIGNED MESSAGE-----\n\nhello\n-----BEGIN PGP SIGNATURE-----\n\n=AAAA\n-----END PGP SIGNATURE-----\n")); !errors.Is(err, domain.ErrSignatureInvalid) {
		t.Errorf("bad clearsigned sig = %v", err)
	}

	// CompareDebVersions with trailing non-digits and empty
	if upstream.CompareDebVersions("1.0~alpha", "1.0") != -1 || upstream.CompareDebVersions("1.0", "1.0~alpha") != 1 {
		t.Error("CompareDebVersions ~ check failed")
	}

	// PGDG fetchBytes oversize / bad URL
	oversizeSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(bytes.Repeat([]byte("x"), 5<<20))
	}))
	defer oversizeSrv.Close()
	pgOver := &upstream.PGDGClient{PrimaryBase: oversizeSrv.URL, ArchiveBase: oversizeSrv.URL, HTTP: oversizeSrv.Client(), SupportedMajors: []string{"18"}}
	if _, err := pgOver.Resolve(context.Background(), domain.RuntimeRef{Engine: domain.Postgres, Version: "18.2"}, "amd64/ubuntu-24.04"); !errors.Is(err, domain.ErrUpstreamUnreachable) {
		t.Errorf("oversize InRelease err = %v", err)
	}

	// Catalog sortAvailable different engines and matchesSeries non-matching custom engine
	custom2 := &upstream.Catalog{
		Embedded: fakeEmbCatalog{refs: []domain.RuntimeRef{
			{Engine: "clickhouse", Version: "26.3.1"},
		}},
	}
	if r := custom2.AvailableReport(context.Background(), "clickhouse", "25", []string{"amd64"}); len(r.Items) != 0 {
		t.Errorf("non-matching series = %+v", r.Items)
	}

	// Hit Catalog.Lookup embedded success, HostGLIBC during MySQL Resolve, and PGDG archive 500 in AvailableVersions
	{
		emb, _ := catalog.Default()
		now := time.Now().UTC().Truncate(time.Second)
		ent, fpr := generateTestEntity(t, "cov-hit", now.Add(-time.Hour), 0)
		tarBytes := []byte("mysql-tar")
		sigBytes := detachSignArmoredTest(t, ent, tarBytes, now)
		inRel := makeInRelease(t, ent, "noble-pgdg", map[string][]byte{"main/binary-amd64/Packages": []byte(" ")})
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/downloads/mysql/":
				_, _ = w.Write([]byte(`<select id="version"></select>`))
			case "/archives/community/":
				if r.URL.Query().Get("version") == "" {
					_, _ = w.Write([]byte(`<select id="version"><option value="8.0.40">8.0.40</option></select>`))
					return
				}
				_, _ = w.Write([]byte(`(mysql-8.0.40-linux-glibc2.17-x86_64-minimal.tar.xz)`))
			case "/archives/mysql-8.0/mysql-8.0.40-linux-glibc2.17-x86_64-minimal.tar.xz.asc":
				_, _ = w.Write(sigBytes)
			case "/archives/mysql-8.0/mysql-8.0.40-linux-glibc2.17-x86_64-minimal.tar.xz":
				_, _ = w.Write(tarBytes)
			case "/dists/noble-pgdg/InRelease":
				_, _ = w.Write(inRel)
			case "/dists/noble-pgdg/main/binary-amd64/Packages":
				_, _ = w.Write([]byte(" "))
			case "/dists/noble-pgdg-archive/InRelease":
				w.WriteHeader(http.StatusInternalServerError)
			}
		}))
		defer srv.Close()

		fullCat := &upstream.Catalog{
			Embedded:  emb,
			HostGLIBC: func() string { return "2.39" },
			PGDG: &upstream.PGDGClient{
				PrimaryBase: srv.URL, ArchiveBase: srv.URL, HTTP: srv.Client(),
				Keyring: openpgp.EntityList{ent}, Fingerprints: []string{fpr},
				SupportedMajors: []string{"18"},
			},
			MySQL: &upstream.MySQLClient{
				DownloadsBase: srv.URL + "/downloads/mysql",
				ArchivesBase:  srv.URL + "/archives/community",
				CDNBase:       srv.URL,
				HTTP:          srv.Client(),
				Keyring:       openpgp.EntityList{ent},
				Fingerprints:  []string{fpr},
				CacheDir:      t.TempDir(),
			},
		}
		if arts, err := fullCat.Lookup(domain.RuntimeRef{Engine: domain.MySQL, Version: "8.4.13"}, "amd64"); err != nil || len(arts) != 1 {
			t.Errorf("Lookup embedded = %v %v", arts, err)
		}
		if arts, err := fullCat.Resolve(context.Background(), domain.RuntimeRef{Engine: domain.MySQL, Version: "8.0.40"}, "amd64"); err != nil || len(arts) != 1 {
			t.Errorf("Resolve mysql via Catalog = %v %v", arts, err)
		}
		if _, err := fullCat.PGDG.AvailableVersions(context.Background(), "18", "amd64", "ubuntu-24.04"); err == nil {
			t.Error("expected archive 500 error in AvailableVersions")
		}
		if !upstream.SupportedMySQLSeriesMatch("") || !upstream.MySQLSeriesMatch("8.0.40", "") {
			t.Error("empty series filter should match")
		}
		armRep := fullCat.AvailableReport(context.Background(), domain.MySQL, "8.0", []string{"arm64/ubuntu-24.04"})
		if len(armRep.Items) == 0 {
			t.Errorf("armRep = %+v", armRep)
		}
	}

	// LoadPinnedKeyring error paths + sortAvailable multi-engine + compareDottedNumeric unequal lengths
	if _, err := upstream.LoadPinnedKeyring([][]byte{[]byte("bad armor")}, []string{"AAAA"}); err == nil {
		t.Error("expected bad armor error")
	}
	if _, err := upstream.LoadPinnedKeyring(nil, nil); err == nil {
		t.Error("expected empty keyring error")
	}
	var keyBuf bytes.Buffer
	_ = ent.Serialize(&keyBuf)
	var armorKey bytes.Buffer
	w, _ := armor.Encode(&armorKey, openpgp.PublicKeyType, nil)
	_, _ = w.Write(keyBuf.Bytes())
	_ = w.Close()
	if _, err := upstream.LoadPinnedKeyring([][]byte{armorKey.Bytes()}, []string{"DEAD"}); err == nil {
		t.Error("expected fingerprint mismatch error")
	}
	if _, err := upstream.LoadPinnedKeyring([][]byte{armorKey.Bytes()}, []string{}); err == nil {
		t.Error("expected unexpected fingerprint error")
	}

	// MySQL parseSeries edge cases & downloadAndVerify non-200 / unreachable sig without fallback
	if upstream.MySQLSeriesMatch("bad", "8.0") || upstream.SupportedMySQLSeriesMatch("8.1") {
		t.Error("expected false for invalid/8.1")
	}

	// Catalog: duplicate platforms, non-min-bound missing PG version (18.6 > 18.2 missing on 26.04), and MySQL sigURL dial error
	{
		now := time.Now().UTC().Truncate(time.Second)
		ent, fpr := generateTestEntity(t, "cat-edge", now.Add(-time.Hour), 0)
		dummy := []byte("deb")
		noblePkgs := pkgStanza("postgresql-18", "18.5-1.pgdg24.04+1", "pool/main/p/postgresql-18/postgresql-18_18.5.deb", dummy) +
			pkgStanza("postgresql-client-18", "18.5-1.pgdg24.04+1", "pool/main/p/postgresql-18/postgresql-client-18_18.5.deb", dummy) +
			pkgStanza("libpq5", "19.0-2.pgdg24.04+1", "pool/main/p/postgresql-19/libpq5_19.0.deb", dummy)
		nobleGZ := gzipBytes(t, []byte(noblePkgs))
		nobleInRel := makeInRelease(t, ent, "noble-pgdg", map[string][]byte{"main/binary-amd64/Packages.gz": nobleGZ})

		resolutePkgs := pkgStanza("postgresql-18", "18.2-1.pgdg26.04+1", "pool/main/p/postgresql-18/postgresql-18_18.2.deb", dummy) +
			pkgStanza("postgresql-client-18", "18.2-1.pgdg26.04+1", "pool/main/p/postgresql-18/postgresql-client-18_18.2.deb", dummy) +
			pkgStanza("libpq5", "19.0-2.pgdg26.04+1", "pool/main/p/postgresql-19/libpq5_19.0.deb", dummy)
		resoluteGZ := gzipBytes(t, []byte(resolutePkgs))
		resoluteInRel := makeInRelease(t, ent, "resolute-pgdg", map[string][]byte{"main/binary-amd64/Packages.gz": resoluteGZ})

		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/dists/noble-pgdg/InRelease":
				_, _ = w.Write(nobleInRel)
			case "/dists/noble-pgdg/main/binary-amd64/Packages.gz":
				_, _ = w.Write(nobleGZ)
			case "/dists/resolute-pgdg/InRelease":
				_, _ = w.Write(resoluteInRel)
			case "/dists/resolute-pgdg/main/binary-amd64/Packages.gz":
				_, _ = w.Write(resoluteGZ)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		emb, _ := catalog.Default()
		cat := &upstream.Catalog{
			Embedded: emb,
			PGDG: &upstream.PGDGClient{
				PrimaryBase: srv.URL, ArchiveBase: srv.URL, HTTP: srv.Client(),
				Keyring: openpgp.EntityList{ent}, Fingerprints: []string{fpr},
				SupportedMajors: []string{"18"},
			},
		}
		rep := cat.AvailableReport(context.Background(), domain.Postgres, "18", []string{"amd64/ubuntu-24.04", "amd64/ubuntu-24.04", "amd64/ubuntu-26.04"})
		found185 := false
		for _, it := range rep.Items {
			if it.Runtime == "postgres@18.5" && !it.Compatible && strings.Contains(it.Reason, "Not published for amd64/ubuntu-26.04") {
				found185 = true
			}
		}
		if !found185 {
			t.Errorf("expected postgres@18.5 missing on 26.04, got %+v", rep.Items)
		}

		// Dead sig host with no valid fallback
		deadSigSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/downloads/mysql/":
				_, _ = w.Write([]byte(`<select id="version"></select>`))
			case "/archives/community/":
				if r.URL.Query().Get("version") == "" {
					_, _ = w.Write([]byte(`<select id="version"><option value="8.0.40">8.0.40</option></select>`))
					return
				}
				_, _ = w.Write([]byte(`(mysql-8.0.40-linux-glibc2.17-x86_64-minimal.tar.xz) <a class="signature" href="https://127.0.0.1:1/sig.asc">sig</a>`))
			}
		}))
		defer deadSigSrv.Close()
		deadClient := &upstream.MySQLClient{
			DownloadsBase: deadSigSrv.URL + "/downloads/mysql",
			ArchivesBase:  deadSigSrv.URL + "/archives/community",
			CDNBase:       "https://127.0.0.1:1",
			HTTP:          deadSigSrv.Client(),
			Keyring:       openpgp.EntityList{ent},
			Fingerprints:  []string{fpr},
			CacheDir:      t.TempDir(),
		}
		if _, err := deadClient.Resolve(context.Background(), domain.RuntimeRef{Engine: domain.MySQL, Version: "8.0.40"}, "amd64", ""); !errors.Is(err, domain.ErrUpstreamUnreachable) {
			t.Errorf("dead sig err = %v", err)
		}

		// PGDG Packages.gz connection closed mid-stream after valid InRelease
		var pSrv *httptest.Server
		pSrv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/dists/noble-pgdg/InRelease":
				_, _ = w.Write(nobleInRel)
			case "/dists/noble-pgdg/main/binary-amd64/Packages.gz":
				pSrv.CloseClientConnections()
			}
		}))
		defer pSrv.Close()
		pgFailPkgs := &upstream.PGDGClient{
			PrimaryBase: pSrv.URL, ArchiveBase: pSrv.URL, HTTP: pSrv.Client(),
			Keyring: openpgp.EntityList{ent}, Fingerprints: []string{fpr},
			SupportedMajors: []string{"18"},
		}
		if _, err := pgFailPkgs.Resolve(context.Background(), domain.RuntimeRef{Engine: domain.Postgres, Version: "18.5"}, "amd64/ubuntu-24.04"); !errors.Is(err, domain.ErrUpstreamUnreachable) {
			t.Errorf("Packages.gz conn drop err = %v", err)
		}

		// compareDottedNumeric unequal lengths (8.0 vs 8.0.1) via arm64 cutoff + SortAvailable
		if repMixed := (&upstream.Catalog{Embedded: fakeEmbCatalog{refs: []domain.RuntimeRef{
			{Engine: domain.MySQL, Version: "8.0"},
			{Engine: domain.MySQL, Version: "8.0.31"},
		}}}).AvailableReport(context.Background(), domain.MySQL, "", []string{"arm64"}); len(repMixed.Items) != 2 {
			t.Errorf("repMixed = %+v", repMixed.Items)
		}

		// Valid sigURL on alive server + dead CDNBase hits tarball dial error in downloadAndVerify
		aliveSigSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/downloads/mysql/":
				_, _ = w.Write([]byte(`<select id="version"></select>`))
			case "/archives/community/":
				if r.URL.Query().Get("version") == "" {
					_, _ = w.Write([]byte(`<select id="version"><option value="8.0.40">8.0.40</option></select>`))
					return
				}
				_, _ = w.Write([]byte(`(mysql-8.0.40-linux-glibc2.17-x86_64-minimal.tar.xz) <a class="signature" href="/sig.asc">sig</a>`))
			case "/sig.asc":
				_, _ = w.Write(sig)
			}
		}))
		defer aliveSigSrv.Close()
		deadTarClient := &upstream.MySQLClient{
			DownloadsBase: aliveSigSrv.URL + "/downloads/mysql",
			ArchivesBase:  aliveSigSrv.URL + "/archives/community",
			WebBase:       aliveSigSrv.URL,
			CDNBase:       deadURL,
			HTTP:          aliveSigSrv.Client(),
			Keyring:       openpgp.EntityList{ent},
			Fingerprints:  []string{fpr},
			CacheDir:      t.TempDir(),
		}
		if _, err := deadTarClient.Resolve(context.Background(), domain.RuntimeRef{Engine: domain.MySQL, Version: "8.0.40"}, "amd64", ""); !errors.Is(err, domain.ErrDownloadFailed) {
			t.Errorf("dead tarball CDN err = %v", err)
		}

		// InRelease with MD5Sum indented section before SHA256 section
		withMD5InRel := clearsignTestMessage(t, ent, []byte("Origin: x\nMD5Sum:\n "+strings.Repeat("b", 32)+" 1 main/binary-amd64/Packages\nSHA256:\n badline\n "+strings.Repeat("a", 64)+" -1 badsize\n "+sha256Hex([]byte(" "))+" 1 main/binary-amd64/Packages\n"), now)
		md5Srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/dists/noble-pgdg/InRelease":
				_, _ = w.Write(withMD5InRel)
			case "/dists/noble-pgdg/main/binary-amd64/Packages":
				_, _ = w.Write([]byte(" "))
			default:
				http.NotFound(w, r)
			}
		}))
		defer md5Srv.Close()
		pgMD5 := &upstream.PGDGClient{
			PrimaryBase: md5Srv.URL, ArchiveBase: md5Srv.URL, HTTP: md5Srv.Client(),
			Keyring: openpgp.EntityList{ent}, Fingerprints: []string{fpr},
			SupportedMajors: []string{"18"},
		}
		if _, err := pgMD5.AvailableVersions(context.Background(), "18", "amd64", "ubuntu-24.04"); err != nil {
			t.Errorf("withMD5InRel err = %v", err)
		}

		// Catalog.Lookup returns ErrUnsupportedDistro when embedded fails with ErrUnsupportedDistro and ClusterArtifacts misses
		if _, err := (&upstream.Catalog{Embedded: emb}).Lookup(domain.RuntimeRef{Engine: domain.Postgres, Version: "18.7"}, "amd64/fedora-40"); !errors.Is(err, domain.ErrUnsupportedDistro) {
			t.Errorf("Lookup ErrUnsupportedDistro = %v", err)
		}

		// PGDG decompressPackages corrupt bz2
		badBZ := []byte("not-bzip2")
		bzInRel := makeInRelease(t, ent, "noble-pgdg", map[string][]byte{"main/binary-amd64/Packages.bz2": badBZ})
		bzSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/dists/noble-pgdg/InRelease":
				_, _ = w.Write(bzInRel)
			case "/dists/noble-pgdg/main/binary-amd64/Packages.bz2":
				_, _ = w.Write(badBZ)
			}
		}))
		defer bzSrv.Close()
		pgBZ := &upstream.PGDGClient{
			PrimaryBase: bzSrv.URL, ArchiveBase: bzSrv.URL, HTTP: bzSrv.Client(),
			Keyring: openpgp.EntityList{ent}, Fingerprints: []string{fpr},
			SupportedMajors: []string{"18"},
		}
		if _, err := pgBZ.AvailableVersions(context.Background(), "18", "amd64", "ubuntu-24.04"); !errors.Is(err, domain.ErrDownloadFailed) {
			t.Errorf("corrupt bz2 err = %v", err)
		}
	}
}

func writeDummyFile(p string) error {
	f, err := os.Create(p)
	if err != nil {
		return err
	}
	return f.Close()
}

func catMixedEngines(t *testing.T) []domain.AvailableRuntime {
	t.Helper()
	fake := fakeEmbCatalog{refs: []domain.RuntimeRef{
		{Engine: domain.Postgres, Version: "18.7"},
		{Engine: domain.MySQL, Version: "8.4.13"},
	}}
	cat := &upstream.Catalog{Embedded: fake}
	// Call AvailableReport for each and combine via sort check; embeddedOnlyReport for mysql/postgres covers matchesSeries
	my := cat.AvailableReport(context.Background(), domain.MySQL, "8.4", []string{"amd64"}).Items
	pg := cat.AvailableReport(context.Background(), domain.Postgres, "18", []string{"amd64/ubuntu-24.04"}).Items
	return append(my, pg...)
}
