package upstream_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/upstream"
)

func TestMariaDB_LTS一覧取得とPreGA除外と署名検証とarm64拒否を行う(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	ent, fpr := generateTestEntity(t, "mariadb", now.Add(-time.Hour), 0)
	otherEnt, _ := generateTestEntity(t, "other", now.Add(-time.Hour), 0)

	tar11412 := []byte("fake-mariadb-11.4.12-tarball-payload")
	sig11412 := string(detachSignArmoredTest(t, ent, tar11412, now))
	badSig := string(detachSignArmoredTest(t, otherEnt, tar11412, now))

	tar101119 := []byte("fake-mariadb-10.11.19-tarball-payload")
	sig101119 := string(detachSignArmoredTest(t, ent, tar101119, now))

	badSigMode := false
	corruptTarMode := false

	type relFile struct {
		FileName  string `json:"file_name"`
		Signature string `json:"signature"`
		Checksum  struct {
			SHA256Sum string `json:"sha256sum"`
		} `json:"checksum"`
	}
	type relEntry struct {
		ReleaseName string    `json:"release_name"`
		Files       []relFile `json:"files"`
	}

	makeSeriesPayload := func(entries map[string]relEntry) []byte {
		b, _ := json.Marshal(map[string]any{"releases": entries})
		return b
	}

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rest-api/mariadb/10.11/":
			_, _ = w.Write(makeSeriesPayload(map[string]relEntry{
				"10.11.0": {ReleaseName: "MariaDB Server 10.11.0 Alpha", Files: []relFile{{FileName: "mariadb-10.11.0-linux-systemd-x86_64.tar.gz", Signature: sig101119}}},
				"10.11.1": {ReleaseName: "MariaDB Server 10.11.1 RC", Files: []relFile{{FileName: "mariadb-10.11.1-linux-systemd-x86_64.tar.gz", Signature: sig101119}}},
				"10.11.19": {ReleaseName: "MariaDB Server 10.11.19", Files: []relFile{{
					FileName: "mariadb-10.11.19-linux-systemd-x86_64.tar.gz",
					Signature: sig101119,
				}}},
			}))
		case "/rest-api/mariadb/11.4/":
			f := relFile{FileName: "mariadb-11.4.12-linux-systemd-x86_64.tar.gz", Signature: sig11412}
			f.Checksum.SHA256Sum = sha256Hex(tar11412)
			_, _ = w.Write(makeSeriesPayload(map[string]relEntry{
				"11.4.0":     {ReleaseName: "MariaDB Server 11.4.0", Files: []relFile{{FileName: "mariadb-11.4.0.tar.gz"}}},
				"11.4.1":     {ReleaseName: "MariaDB Server 11.4.1 RC", Files: []relFile{{FileName: "mariadb-11.4.1-linux-systemd-x86_64.tar.gz", Signature: sig11412}}},
				"11.4.1-rc1": {ReleaseName: "MariaDB Server 11.4.1", Files: []relFile{{FileName: "mariadb-11.4.1-rc1-linux-systemd-x86_64.tar.gz", Signature: sig11412}}},
				"11.4.2":     {ReleaseName: "MariaDB Server 11.4.2 RC 1", Files: []relFile{{FileName: "mariadb-11.4.2-linux-systemd-x86_64.tar.gz", Signature: sig11412}}},
				"11.4.12":    {ReleaseName: "MariaDB Server 11.4.12", Files: []relFile{f}},
			}))
		case "/rest-api/mariadb/11.8/":
			_, _ = w.Write(makeSeriesPayload(map[string]relEntry{
				"11.8.10": {ReleaseName: "MariaDB Server 11.8.10", Files: []relFile{{FileName: "mariadb-11.8.10-linux-systemd-x86_64.tar.gz", Signature: sig11412}}},
			}))
		case "/rest-api/mariadb/12.3/":
			_, _ = w.Write(makeSeriesPayload(map[string]relEntry{
				"12.3.4": {ReleaseName: "MariaDB Server 12.3.4", Files: []relFile{{FileName: "mariadb-12.3.4-linux-systemd-x86_64.tar.gz", Signature: sig11412}}},
			}))
		case "/mariadb-11.4.12/bintar-linux-systemd-x86_64/mariadb-11.4.12-linux-systemd-x86_64.tar.gz.asc":
			if badSigMode {
				_, _ = w.Write([]byte(badSig))
				return
			}
			_, _ = w.Write([]byte(sig11412))
		case "/rest-api/mariadb/11.4.12/mariadb-11.4.12-linux-systemd-x86_64.tar.gz":
			if corruptTarMode {
				_, _ = w.Write([]byte("tampered"))
				return
			}
			_, _ = w.Write(tar11412)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cacheDir := t.TempDir()
	client := &upstream.MariaDBClient{
		APIBase:      srv.URL + "/rest-api/mariadb",
		ArchiveBase:  srv.URL,
		HTTP:         srv.Client(),
		Keyring:      openpgp.EntityList{ent},
		Fingerprints: []string{fpr},
		CacheDir:     cacheDir,
		TTL:          time.Minute,
	}

	ctx := context.Background()

	// AvailableVersions excludes Alpha/RC and missing bintar, sorts newest first.
	vers, err := client.AvailableVersions(ctx, "")
	if err != nil {
		t.Fatalf("AvailableVersions: %v", err)
	}
	want := []string{"12.3.4", "11.8.10", "11.4.12", "10.11.19"}
	if !slices.Equal(vers, want) {
		t.Errorf("AvailableVersions = %v, want %v", vers, want)
	}

	// Series filter works for 11.4 and rejects EOL 10.6 / non-LTS 11.7 / 13.1.
	f114, err := client.AvailableVersions(ctx, "11.4")
	if err != nil || !slices.Equal(f114, []string{"11.4.12"}) {
		t.Errorf("AvailableVersions(11.4) = %v, %v", f114, err)
	}
	for _, unsupported := range []string{"10.6", "11.7", "13.1"} {
		if _, err := client.AvailableVersions(ctx, unsupported); !errors.Is(err, domain.ErrRuntimeNotFound) {
			t.Errorf("series %s error = %v, want ErrRuntimeNotFound", unsupported, err)
		}
	}

	// arm64 is unsupported because MariaDB publishes x86_64 generic Linux tarballs only.
	ref := domain.RuntimeRef{Engine: domain.MariaDB, Version: "11.4.12"}
	if _, err := client.Resolve(ctx, ref, "arm64"); !errors.Is(err, domain.ErrUnsupportedArch) {
		t.Errorf("arm64 resolve error = %v, want ErrUnsupportedArch", err)
	}

	// Valid download + PGP + SHA256 verification seeds cache.
	arts, err := client.Resolve(ctx, ref, "amd64")
	if err != nil {
		t.Fatalf("Resolve amd64: %v", err)
	}
	wantSHA := sha256Hex(tar11412)
	if len(arts) != 1 || arts[0].SHA256 != wantSHA || arts[0].Size != int64(len(tar11412)) {
		t.Fatalf("arts = %+v, want sha=%s len=%d", arts, wantSHA, len(tar11412))
	}
	if _, err := os.Stat(filepath.Join(cacheDir, wantSHA)); err != nil {
		t.Errorf("cached artifact missing: %v", err)
	}

	// Wrong PGP signer fails with ErrSignatureInvalid.
	badSigMode = true
	if _, err := client.Resolve(ctx, ref, "amd64"); !errors.Is(err, domain.ErrSignatureInvalid) {
		t.Errorf("bad sig error = %v, want ErrSignatureInvalid", err)
	}
	badSigMode = false

	// Tampered archive bytes fail before passing.
	corruptTarMode = true
	if _, err := client.Resolve(ctx, ref, "amd64"); err == nil {
		t.Errorf("tampered tarball succeeded")
	}
	corruptTarMode = false

	// TTL cache avoids duplicate network calls within TTL.
	nowClock := now
	client.Now = func() time.Time { return nowClock }
	client.SupportedSeries = []string{"11.4"}
	if v1, err := client.AvailableVersions(ctx, ""); err != nil || len(v1) != 1 {
		t.Fatalf("first AvailableVersions = %v, %v", v1, err)
	}
	nowClock = nowClock.Add(30 * time.Second)
	if v2, err := client.AvailableVersions(ctx, "11"); err != nil || len(v2) != 1 {
		t.Fatalf("cached AvailableVersions = %v, %v", v2, err)
	}
}

func TestMariaDB_ヘルパーと異常系を網羅する(t *testing.T) {
	c, err := upstream.NewMariaDBClient(nil, t.TempDir())
	if err != nil {
		t.Fatalf("NewMariaDBClient: %v", err)
	}
	if len(c.SupportedSeries) != 4 || c.HTTP == nil || c.HTTP.CheckRedirect == nil {
		t.Errorf("SupportedSeries/HTTP = %v / %v", c.SupportedSeries, c.HTTP)
	}
	badRedirReq, _ := http.NewRequest(http.MethodGet, "http://insecure.invalid/x", nil)
	if err := c.HTTP.CheckRedirect(badRedirReq, nil); err == nil {
		t.Errorf("non-https redirect must fail")
	}
	okRedirReq, _ := http.NewRequest(http.MethodGet, "https://mirror.invalid/x", nil)
	if err := c.HTTP.CheckRedirect(okRedirReq, nil); err != nil {
		t.Errorf("https redirect failed: %v", err)
	}
	if err := c.HTTP.CheckRedirect(okRedirReq, make([]*http.Request, 10)); err == nil {
		t.Errorf("too many redirects must fail")
	}

	if !upstream.SupportsMariaDBVersion("11.4.14") || upstream.SupportsMariaDBVersion("10.6.18") || upstream.SupportsMariaDBVersion("bad") {
		t.Error("SupportsMariaDBVersion mismatch")
	}
	if !upstream.MariaDBSeriesMatch("11.4.14", "11") || upstream.MariaDBSeriesMatch("11.4.14", "x") {
		t.Error("MariaDBSeriesMatch mismatch")
	}
	if !upstream.SupportedMariaDBSeriesMatch("11") || !upstream.SupportedMariaDBSeriesMatch("") || upstream.SupportedMariaDBSeriesMatch("13") {
		t.Error("SupportedMariaDBSeriesMatch mismatch")
	}

	now := time.Now().UTC().Truncate(time.Second)
	ent, fpr := generateTestEntity(t, "mariadb-err", now.Add(-time.Hour), 0)
	body := []byte("0123456789abcdef")
	sig := string(detachSignArmoredTest(t, ent, body, now))

	mode := "ok"
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rest-api/mariadb/11.4/":
			switch mode {
			case "500":
				http.Error(w, "boom", http.StatusInternalServerError)
			case "badjson":
				_, _ = w.Write([]byte("{bad"))
			case "badsha":
				_, _ = w.Write([]byte(`{"releases":{"":{"release_name":""},"11.4.14":{"release_name":"MariaDB Server 11.4.14","files":[{"file_name":"mariadb-11.4.14-linux-systemd-x86_64.tar.gz","signature":"sig","checksum":{"sha256sum":"deadbeef"}}]}}}`))
			default:
				_, _ = w.Write([]byte(`{"releases":{"11.4.14":{"release_name":"MariaDB Server 11.4.14","files":[{"file_name":"mariadb-11.4.14-linux-systemd-x86_64.tar.gz","signature":"sig"}]}}}`))
			}
		case "/mariadb-11.4.14/bintar-linux-systemd-x86_64/mariadb-11.4.14-linux-systemd-x86_64.tar.gz.asc":
			if mode == "sig404" {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte(sig))
		case "/rest-api/mariadb/11.4.14/mariadb-11.4.14-linux-systemd-x86_64.tar.gz":
			switch mode {
			case "tar404":
				http.NotFound(w, r)
			case "truncated":
				w.Header().Set("Content-Length", "100")
				_, _ = w.Write(body[:4])
			default:
				_, _ = w.Write(body)
			}
		}
	}))
	defer srv.Close()

	cl := &upstream.MariaDBClient{
		APIBase:      srv.URL + "/rest-api/mariadb",
		ArchiveBase:  srv.URL,
		HTTP:         srv.Client(),
		Keyring:      openpgp.EntityList{ent},
		Fingerprints: []string{fpr},
		CacheDir:     t.TempDir(),
	}
	ctx := context.Background()
	ref14 := domain.RuntimeRef{Engine: domain.MariaDB, Version: "11.4.14"}

	// Unsupported LTS and missing patch in loaded series.
	if _, err := cl.Resolve(ctx, domain.RuntimeRef{Engine: domain.MariaDB, Version: "10.6.18"}, "amd64"); !errors.Is(err, domain.ErrRuntimeNotFound) {
		t.Errorf("EOL resolve = %v", err)
	}
	if _, err := cl.Resolve(ctx, domain.RuntimeRef{Engine: domain.MariaDB, Version: "11.4.99"}, "amd64"); !errors.Is(err, domain.ErrRuntimeNotFound) {
		t.Errorf("missing patch resolve = %v", err)
	}

	mode = "sig404"
	if _, err := cl.Resolve(ctx, ref14, "amd64"); !errors.Is(err, domain.ErrSignatureInvalid) {
		t.Errorf("sig404 = %v", err)
	}
	mode = "tar404"
	if _, err := cl.Resolve(ctx, ref14, "amd64"); !errors.Is(err, domain.ErrDownloadFailed) {
		t.Errorf("tar404 = %v", err)
	}
	mode = "truncated"
	if _, err := cl.Resolve(ctx, ref14, "amd64"); !errors.Is(err, domain.ErrDownloadFailed) {
		t.Errorf("truncated = %v", err)
	}
	mode = "badsha"
	if _, err := cl.Resolve(ctx, ref14, "amd64"); !errors.Is(err, domain.ErrDownloadFailed) {
		t.Errorf("badsha = %v", err)
	}
	mode = "ok"
	clNoCache := &upstream.MariaDBClient{
		APIBase:      cl.APIBase,
		ArchiveBase:  cl.ArchiveBase,
		HTTP:         cl.HTTP,
		Keyring:      cl.Keyring,
		Fingerprints: cl.Fingerprints,
	}
	if _, err := clNoCache.Resolve(ctx, ref14, "amd64"); err == nil || !strings.Contains(err.Error(), "CacheDir") {
		t.Errorf("empty CacheDir = %v", err)
	}
	mode = "500"
	if _, err := cl.AvailableVersions(ctx, "11.4"); !errors.Is(err, domain.ErrUpstreamUnreachable) {
		t.Errorf("500 = %v", err)
	}
	mode = "badjson"
	if _, err := cl.AvailableVersions(ctx, "11.4"); err == nil {
		t.Errorf("badjson succeeded")
	}
	mode = "ok"

	// Non-https archive/api URLs rejected safely after cache is populated.
	if _, err := cl.AvailableVersions(ctx, "11.4"); err != nil {
		t.Fatalf("warm cache: %v", err)
	}
	cl.TTL = time.Hour
	cl.ArchiveBase = "http://insecure.test"
	if _, err := cl.Resolve(ctx, ref14, "amd64"); !errors.Is(err, domain.ErrSignatureInvalid) {
		t.Errorf("non-https sig = %v", err)
	}
	cl.ArchiveBase = srv.URL
	cl.APIBase = "http://insecure.test"
	if _, err := cl.Resolve(ctx, ref14, "amd64"); !errors.Is(err, domain.ErrDownloadFailed) {
		t.Errorf("non-https tar = %v", err)
	}

	// Closed server triggers ErrUpstreamUnreachable on cache expiry.
	cl.TTL = 0
	dead := httptest.NewTLSServer(http.NotFoundHandler())
	dead.Close()
	cl.APIBase = dead.URL
	cl.ArchiveBase = dead.URL
	if _, err := cl.AvailableVersions(ctx, "11.4"); !errors.Is(err, domain.ErrUpstreamUnreachable) {
		t.Errorf("dead API = %v", err)
	}
}
