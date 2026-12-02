package upstream_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/catalog"
	"github.com/db-branch/db-branch/internal/infrastructure/upstream"
)

func TestCatalog_組み込みはオフラインで解決しクラスタ共有と上流フォールバックを行う(t *testing.T) {
	emb, err := catalog.Default()
	if err != nil {
		t.Fatal(err)
	}

	// Dead server to simulate air-gapped environment
	deadSrv := httptest.NewTLSServer(http.NotFoundHandler())
	deadURL := deadSrv.URL
	deadSrv.Close()

	pgdg := &upstream.PGDGClient{
		PrimaryBase:     deadURL,
		ArchiveBase:     deadURL,
		HTTP:            deadSrv.Client(),
		SupportedMajors: []string{"17", "18", "19"},
	}
	my := &upstream.MySQLClient{
		DownloadsBase: deadURL,
		ArchivesBase:  deadURL,
		HTTP:          deadSrv.Client(),
		CacheDir:      t.TempDir(),
	}
	mdb := &upstream.MariaDBClient{
		APIBase:     deadURL,
		ArchiveBase: deadURL,
		HTTP:        deadSrv.Client(),
		CacheDir:    t.TempDir(),
	}

	var raftArts []domain.Artifact
	cat := &upstream.Catalog{
		Embedded: emb,
		ClusterArtifacts: func(ref domain.RuntimeRef, platform string) ([]domain.Artifact, bool) {
			if ref.String() == "mysql@8.0.39" && platform == "amd64" && len(raftArts) > 0 {
				return raftArts, true
			}
			return nil, false
		},
		PGDG:      pgdg,
		MySQL:     my,
		MariaDB:   mdb,
		HostGLIBC: func() string { return "2.39" },
	}

	ctx := context.Background()

	// 1. Air-gapped: embedded runtimes still resolve with zero network access
	got, err := cat.ResolveRuntime(ctx, domain.RuntimeRef{Engine: domain.MySQL, Version: "8.4.13"}, "amd64")
	if err != nil || len(got) != 1 {
		t.Fatalf("embedded mysql@8.4.13 offline = %v, %v", got, err)
	}
	gotMDB, err := cat.ResolveRuntime(ctx, domain.RuntimeRef{Engine: domain.MariaDB, Version: "11.4.14"}, "amd64")
	if err != nil || len(gotMDB) != 1 {
		t.Fatalf("embedded mariadb@11.4.14 offline = %v, %v", gotMDB, err)
	}
	gotPG, err := cat.Resolve(ctx, domain.RuntimeRef{Engine: domain.Postgres, Version: "18.7"}, "amd64/ubuntu-24.04")
	if err != nil || len(gotPG) != 3 {
		t.Fatalf("embedded postgres@18.7 offline = %v, %v", gotPG, err)
	}

	// 2. Air-gapped: AvailableReport keeps built-ins and reports upstream error
	rep := cat.AvailableReport(ctx, domain.MySQL, "", []string{"amd64/ubuntu-24.04"})
	if len(rep.Items) == 0 || len(rep.UpstreamErrors) == 0 || len(rep.Warnings) == 0 {
		t.Fatalf("airgap AvailableReport = %+v", rep)
	}
	found84 := false
	for _, it := range rep.Items {
		if it.Runtime == "mysql@8.4.13" && it.Builtin && it.Compatible {
			found84 = true
		}
	}
	if !found84 {
		t.Errorf("missing builtin mysql@8.4.13 in %+v", rep.Items)
	}

	// 3. Raft ClusterArtifacts takes precedence over upstream for Lookup and Resolve
	raftArts = []domain.Artifact{{URL: "https://cdn.mysql.com/x.tar.xz", SHA256: strings.Repeat("a", 64), Size: 42, Ref: domain.RuntimeRef{Engine: domain.MySQL, Version: "8.0.39"}, Arch: "amd64"}}
	if l, err := cat.Lookup(domain.RuntimeRef{Engine: domain.MySQL, Version: "8.0.39"}, "amd64"); err != nil || l[0].Size != 42 {
		t.Errorf("Lookup from ClusterArtifacts = %+v %v", l, err)
	}
	if r, err := cat.Resolve(ctx, domain.RuntimeRef{Engine: domain.MySQL, Version: "8.0.39"}, "amd64"); err != nil || r[0].Size != 42 {
		t.Errorf("Resolve from ClusterArtifacts = %+v %v", r, err)
	}

	// 4. Air-gapped non-builtin fails with ErrUpstreamUnreachable
	if _, err := cat.Resolve(ctx, domain.RuntimeRef{Engine: domain.MySQL, Version: "8.0.38"}, "amd64"); !errors.Is(err, domain.ErrUpstreamUnreachable) {
		t.Errorf("airgap non-builtin err = %v, want ErrUpstreamUnreachable", err)
	}
	if _, err := cat.Resolve(ctx, domain.RuntimeRef{Engine: domain.MariaDB, Version: "11.4.13"}, "amd64"); !errors.Is(err, domain.ErrUpstreamUnreachable) {
		t.Errorf("airgap non-builtin mariadb err = %v, want ErrUpstreamUnreachable", err)
	}

	// 5. MariaDB offline report keeps built-ins + upstream error; arm64 marked unsupported.
	mdbRep := cat.AvailableReport(ctx, domain.MariaDB, "11.4", []string{"amd64/ubuntu-24.04", "arm64/ubuntu-24.04"})
	if len(mdbRep.Items) == 0 || len(mdbRep.UpstreamErrors) == 0 {
		t.Fatalf("mariadb airgap report = %+v", mdbRep)
	}
	if mdbRep.Items[0].Compatible || mdbRep.Items[0].ReasonCode != "unsupported_arch" {
		t.Errorf("mariadb on arm64 cluster = %+v", mdbRep.Items[0])
	}

	// 6. nil MariaDB client yields ErrRuntimeNotFound on non-embedded Resolve.
	cat.MariaDB = nil
	if _, err := cat.Resolve(ctx, domain.RuntimeRef{Engine: domain.MariaDB, Version: "11.4.13"}, "amd64"); !errors.Is(err, domain.ErrRuntimeNotFound) {
		t.Errorf("nil MariaDB client Resolve = %v", err)
	}

	// 7. MariaDB upstream success adds extra version in AvailableReport.
	mdbOKSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"releases":{"11.4.13":{"release_name":"MariaDB Server 11.4.13","files":[{"file_name":"mariadb-11.4.13-linux-systemd-x86_64.tar.gz","signature":"sig"}]}}}`))
	}))
	defer mdbOKSrv.Close()
	cat.MariaDB = &upstream.MariaDBClient{
		APIBase:         mdbOKSrv.URL,
		ArchiveBase:     mdbOKSrv.URL,
		HTTP:            mdbOKSrv.Client(),
		SupportedSeries: []string{"11.4"},
	}
	repOK := cat.AvailableReport(ctx, domain.MariaDB, "11.4", []string{"amd64/ubuntu-24.04"})
	found13 := false
	for _, it := range repOK.Items {
		if it.Runtime == "mariadb@11.4.13" && !it.Builtin && it.Compatible {
			found13 = true
		}
	}
	if !found13 {
		t.Errorf("missing upstream mariadb@11.4.13 in %+v", repOK.Items)
	}
}

func TestCatalog_混合OSクラスタとarm64クラスタで非互換の理由を付ける(t *testing.T) {
	emb, _ := catalog.Default()
	now := time.Now().UTC().Truncate(time.Second)
	ent, fpr := generateTestEntity(t, "pgdg", now.Add(-time.Hour), 0)

	dummy := []byte("deb")
	noblePkgs := pkgStanza("postgresql-18", "18.0-1.pgdg24.04+1", "pool/main/p/postgresql-18/postgresql-18_18.0.deb", dummy) +
		pkgStanza("postgresql-client-18", "18.0-1.pgdg24.04+1", "pool/main/p/postgresql-18/postgresql-client-18_18.0.deb", dummy) +
		pkgStanza("postgresql-18", "18.2-1.pgdg24.04+1", "pool/main/p/postgresql-18/postgresql-18_18.2.deb", dummy) +
		pkgStanza("postgresql-client-18", "18.2-1.pgdg24.04+1", "pool/main/p/postgresql-18/postgresql-client-18_18.2.deb", dummy) +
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
			_, _ = w.Write([]byte(`<select id="version"><option value="8.0">8.0.46</option></select>`))
		case "/archives/community/":
			_, _ = w.Write([]byte(`<select id="version"><option value="5.7.44">5.7.44</option></select>`))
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
			SupportedMajors: []string{"17", "18", "19"}, TTL: time.Minute, Now: time.Now,
		},
		MySQL: &upstream.MySQLClient{
			DownloadsBase: srv.URL + "/downloads/mysql", ArchivesBase: srv.URL + "/archives/community",
			HTTP: srv.Client(), CacheDir: t.TempDir(), TTL: time.Minute, Now: time.Now,
		},
	}

	ctx := context.Background()
	// Mixed OS cluster: ubuntu-24.04 + ubuntu-26.04 -> postgres@18.0 marked incompatible with reason
	pgRep := cat.AvailableReport(ctx, domain.Postgres, "18", []string{"amd64/ubuntu-24.04", "amd64/ubuntu-26.04"})
	var item180, item182 *domain.AvailableRuntime
	for i := range pgRep.Items {
		switch pgRep.Items[i].Runtime {
		case "postgres@18.0":
			item180 = &pgRep.Items[i]
		case "postgres@18.2":
			item182 = &pgRep.Items[i]
		}
	}
	if item180 == nil || item180.Compatible || !strings.Contains(item180.Reason, "18.2") || !strings.Contains(item180.Reason, "ubuntu-26.04") || len(item180.Nodes) != 1 || item180.Nodes[0] != "amd64/ubuntu-26.04" {
		t.Errorf("postgres@18.0 = %+v", item180)
	}
	if item182 == nil || !item182.Compatible {
		t.Errorf("postgres@18.2 = %+v", item182)
	}

	// arm64 cluster -> mysql@5.7.44 marked incompatible (no arm64 build)
	myRep := cat.AvailableReport(ctx, domain.MySQL, "", []string{"amd64/ubuntu-24.04", "arm64/ubuntu-24.04"})
	var item57 *domain.AvailableRuntime
	for i := range myRep.Items {
		if myRep.Items[i].Runtime == "mysql@5.7.44" {
			item57 = &myRep.Items[i]
		}
	}
	if item57 == nil || item57.Compatible || !strings.Contains(item57.Reason, "arm64") || len(item57.Nodes) != 1 || item57.Nodes[0] != "arm64/ubuntu-24.04" {
		t.Errorf("mysql@5.7.44 on mixed arch = %+v", item57)
	}

	// Empty engine with series=8.0 skips PGDG (no bogus PG error); series=18 skips MySQL (no bogus MySQL error).
	rep80 := cat.AvailableReport(ctx, "", "8.0", []string{"amd64/ubuntu-24.04"})
	if len(rep80.UpstreamErrors) != 0 || len(rep80.Items) == 0 || rep80.Items[0].Engine != "mysql" {
		t.Errorf("engine=\"\" series=8.0 = %+v", rep80)
	}
	rep18 := cat.AvailableReport(ctx, "", "18", []string{"amd64/ubuntu-24.04"})
	if len(rep18.UpstreamErrors) != 0 || len(rep18.Items) == 0 || rep18.Items[0].Engine != "postgres" {
		t.Errorf("engine=\"\" series=18 = %+v", rep18)
	}

	// Empty engine merges mysql, mariadb and postgres items.
	allRep := cat.AvailableReport(ctx, "", "", []string{"amd64/ubuntu-24.04"})
	var hasMy, hasMDB, hasPG bool
	for _, it := range allRep.Items {
		switch it.Engine {
		case "mysql":
			hasMy = true
		case "mariadb":
			hasMDB = true
		case "postgres":
			hasPG = true
		}
	}
	if !hasMy || !hasMDB || !hasPG {
		t.Errorf("empty engine AvailableReport missing engines: %+v", allRep.Items)
	}

	// IsLeader=true bypasses PeerResolve and uses upstream directly.
	peerCalled := false
	cat.PeerResolve = func(context.Context, domain.RuntimeRef, string) ([]domain.Artifact, error) {
		peerCalled = true
		return nil, errors.New("should not call peer on leader")
	}
	cat.IsLeader = func() bool { return true }
	if _, err := cat.Resolve(ctx, domain.RuntimeRef{Engine: domain.MySQL, Version: "8.0.39"}, "amd64"); err == nil && peerCalled {
		t.Error("leader called PeerResolve")
	}
	if peerCalled {
		t.Error("leader should not invoke PeerResolve")
	}
	cat.IsLeader = func() bool { return false }
	_, _ = cat.Resolve(ctx, domain.RuntimeRef{Engine: domain.MySQL, Version: "8.0.39"}, "amd64")
	if !peerCalled {
		t.Error("follower did not invoke PeerResolve")
	}
}
