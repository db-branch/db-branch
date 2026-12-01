package upstream_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/upstream"
)

func gzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func makeInRelease(t *testing.T, ent *openpgp.Entity, suite string, files map[string][]byte) []byte {
	t.Helper()
	var b strings.Builder
	fmt.Fprintf(&b, "Origin: apt.postgresql.org\nSuite: %s\nCodename: %s\nSHA256:\n", suite, suite)
	for path, raw := range files {
		fmt.Fprintf(&b, " %s %d %s\n", sha256Hex(raw), len(raw), path)
	}
	return clearsignTestMessage(t, ent, []byte(b.String()), time.Now().UTC().Truncate(time.Second))
}

func pkgStanza(pkg, ver, filename string, content []byte) string {
	return fmt.Sprintf("Package: %s\nVersion: %s\nArchitecture: amd64\nFilename: %s\nSize: %d\nSHA256: %s\n\n",
		pkg, ver, filename, len(content), sha256Hex(content))
}

func TestCompareDebVersions_Debianポリシー準拠で比較する(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"18.7-1.pgdg24.04+5", "18.7-1.pgdg24.04+2", 1},
		{"18.7-1.pgdg24.04+2", "18.6-1.pgdg24.04+1", 1},
		{"18.10-1.pgdg24.04+1", "18.2-1.pgdg24.04+1", 1},
		{"19~beta1-1", "19.0-1", -1},
		{"1:18.0-1", "19.0-1", 1},
		{"18.2-1", "18.2-1", 0},
	}
	for _, tc := range cases {
		if got := upstream.CompareDebVersions(tc.a, tc.b); got != tc.want {
			t.Errorf("CompareDebVersions(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestPGDG_InRelease署名とPackages検証を経て3パーツを解決する(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	ent, fpr := generateTestEntity(t, "pgdg", now.Add(-time.Hour), 0)

	srv187 := []byte("deb-srv-18.7")
	cli187 := []byte("deb-cli-18.7")
	srv180 := []byte("deb-srv-18.0")
	cli180 := []byte("deb-cli-18.0")
	libpq := []byte("deb-libpq-19.0")

	primaryPkgs := pkgStanza("postgresql-18", "18.7-1.pgdg24.04+2", "pool/main/p/postgresql-18/postgresql-18_18.7-1.pgdg24.04+2_amd64.deb", srv187) +
		pkgStanza("postgresql-18", "18.7-1.pgdg24.04+5", "pool/main/p/postgresql-18/postgresql-18_18.7-1.pgdg24.04+5_amd64.deb", srv187) +
		pkgStanza("postgresql-client-18", "18.7-1.pgdg24.04+5", "pool/main/p/postgresql-18/postgresql-client-18_18.7-1.pgdg24.04+5_amd64.deb", cli187) +
		pkgStanza("postgresql-19", "19~beta1-1.pgdg24.04+1", "pool/main/p/postgresql-19/postgresql-19_19~beta1-1_amd64.deb", srv187) +
		pkgStanza("libpq5", "19.0-2.pgdg24.04+1", "pool/main/p/postgresql-19/libpq5_19.0-2.pgdg24.04+1_amd64.deb", libpq)
	primaryGZ := gzipBytes(t, []byte(primaryPkgs))
	primaryInRel := makeInRelease(t, ent, "noble-pgdg", map[string][]byte{
		"main/binary-amd64/Packages.gz": primaryGZ,
	})

	archivePkgs := pkgStanza("postgresql-18", "18.0-1.pgdg24.04+3", "pool/main/p/postgresql-18/postgresql-18_18.0-1.pgdg24.04+3_amd64.deb", srv180) +
		pkgStanza("postgresql-client-18", "18.0-1.pgdg24.04+3", "pool/main/p/postgresql-18/postgresql-client-18_18.0-1.pgdg24.04+3_amd64.deb", cli180)
	archiveInRel := makeInRelease(t, ent, "noble-pgdg-archive", map[string][]byte{
		"main/binary-amd64/Packages": []byte(archivePkgs),
	})

	var primaryHits atomic.Int32
	primarySrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/dists/noble-pgdg/InRelease":
			primaryHits.Add(1)
			_, _ = w.Write(primaryInRel)
		case "/dists/noble-pgdg/main/binary-amd64/Packages.gz":
			_, _ = w.Write(primaryGZ)
		default:
			http.NotFound(w, r)
		}
	}))
	defer primarySrv.Close()

	archiveSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/dists/noble-pgdg-archive/InRelease":
			_, _ = w.Write(archiveInRel)
		case "/dists/noble-pgdg-archive/main/binary-amd64/Packages":
			_, _ = w.Write([]byte(archivePkgs))
		default:
			http.NotFound(w, r)
		}
	}))
	defer archiveSrv.Close()

	client := &upstream.PGDGClient{
		PrimaryBase:     primarySrv.URL,
		ArchiveBase:     archiveSrv.URL,
		HTTP:            primarySrv.Client(),
		Keyring:         openpgp.EntityList{ent},
		Fingerprints:    []string{fpr},
		SupportedMajors: []string{"17", "18", "19"},
		TTL:             10 * time.Minute,
		Now:             time.Now,
	}

	// Resolve 18.7 -> picks +5 revision from primary
	ctx := context.Background()
	arts, err := client.Resolve(ctx, domain.RuntimeRef{Engine: domain.Postgres, Version: "18.7"}, "amd64/ubuntu-24.04")
	if err != nil {
		t.Fatalf("Resolve 18.7: %v", err)
	}
	if len(arts) != 3 ||
		!strings.HasSuffix(arts[0].URL, "postgresql-18_18.7-1.pgdg24.04+5_amd64.deb") ||
		!strings.HasSuffix(arts[1].URL, "postgresql-client-18_18.7-1.pgdg24.04+5_amd64.deb") ||
		!strings.HasSuffix(arts[2].URL, "libpq5_19.0-2.pgdg24.04+1_amd64.deb") {
		t.Fatalf("arts 18.7 = %+v", arts)
	}

	// Resolve 18.0 -> picks server/client from archive + libpq5 from primary; cached InRelease reused.
	arts180, err := client.Resolve(ctx, domain.RuntimeRef{Engine: domain.Postgres, Version: "18.0"}, "amd64/ubuntu-24.04")
	if err != nil {
		t.Fatalf("Resolve 18.0: %v", err)
	}
	if len(arts180) != 3 ||
		!strings.HasPrefix(arts180[0].URL, archiveSrv.URL) ||
		!strings.HasPrefix(arts180[2].URL, primarySrv.URL) ||
		arts180[0].SHA256 != sha256Hex(srv180) {
		t.Fatalf("arts 18.0 = %+v", arts180)
	}
	if primaryHits.Load() != 1 {
		t.Errorf("expected InRelease cached (1 hit), got %d", primaryHits.Load())
	}

	// AvailableVersions excludes ~beta1
	avail, err := client.AvailableVersions(ctx, "18", "amd64", "ubuntu-24.04")
	if err != nil {
		t.Fatalf("AvailableVersions: %v", err)
	}
	if len(avail) != 2 || avail[0] != "18.7" || avail[1] != "18.0" {
		t.Errorf("avail = %v, want [18.7 18.0]", avail)
	}
}

func TestPGDG_未配布OS版や署名不一致やPackages改ざんを理由付きで止める(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	ent, fpr := generateTestEntity(t, "pgdg", now.Add(-time.Hour), 0)
	evil, _ := generateTestEntity(t, "evil", now.Add(-time.Hour), 0)

	srv182 := []byte("deb-18.2")
	pkgs := pkgStanza("postgresql-18", "18.2-1.pgdg26.04+1", "pool/main/p/postgresql-18/postgresql-18_18.2-1.pgdg26.04+1_amd64.deb", srv182) +
		pkgStanza("postgresql-client-18", "18.2-1.pgdg26.04+1", "pool/main/p/postgresql-18/postgresql-client-18_18.2-1.pgdg26.04+1_amd64.deb", srv182) +
		pkgStanza("libpq5", "19.0-2.pgdg26.04+1", "pool/main/p/postgresql-19/libpq5_19.0-2.pgdg26.04+1_amd64.deb", srv182)
	pkgsGZ := gzipBytes(t, []byte(pkgs))
	validInRel := makeInRelease(t, ent, "resolute-pgdg", map[string][]byte{
		"main/binary-amd64/Packages.gz": pkgsGZ,
	})

	mode := "ok"
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/InRelease") && strings.Contains(r.URL.Path, "resolute-pgdg-archive"):
			http.NotFound(w, r)
		case r.URL.Path == "/dists/resolute-pgdg/InRelease":
			switch mode {
			case "bad_sig":
				_, _ = w.Write(makeInRelease(t, evil, "resolute-pgdg", map[string][]byte{"main/binary-amd64/Packages.gz": pkgsGZ}))
			default:
				_, _ = w.Write(validInRel)
			}
		case r.URL.Path == "/dists/resolute-pgdg/main/binary-amd64/Packages.gz":
			if mode == "tamper_pkgs" {
				_, _ = w.Write(gzipBytes(t, []byte("tampered")))
				return
			}
			_, _ = w.Write(pkgsGZ)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	newClient := func() *upstream.PGDGClient {
		return &upstream.PGDGClient{
			PrimaryBase:     srv.URL,
			ArchiveBase:     srv.URL,
			HTTP:            srv.Client(),
			Keyring:         openpgp.EntityList{ent, evil},
			Fingerprints:    []string{fpr},
			SupportedMajors: []string{"17", "18", "19"},
			TTL:             0,
			Now:             time.Now,
		}
	}

	ctx := context.Background()
	c := newClient()

	// 1. Version older than minimum published for ubuntu-26.04 (18.0 < 18.2)
	_, err := c.Resolve(ctx, domain.RuntimeRef{Engine: domain.Postgres, Version: "18.0"}, "amd64/ubuntu-26.04")
	if !errors.Is(err, domain.ErrUnsupportedDistro) || !strings.Contains(err.Error(), "18.2") || !strings.Contains(err.Error(), "ubuntu-26.04") {
		t.Errorf("18.0 on 26.04 err = %v", err)
	}

	// 2. Non-existent minor (18.99)
	_, err = c.Resolve(ctx, domain.RuntimeRef{Engine: domain.Postgres, Version: "18.99"}, "amd64/ubuntu-26.04")
	if !errors.Is(err, domain.ErrRuntimeNotFound) {
		t.Errorf("18.99 err = %v", err)
	}

	// 3. Unsupported major (16.4)
	_, err = c.Resolve(ctx, domain.RuntimeRef{Engine: domain.Postgres, Version: "16.4"}, "amd64/ubuntu-26.04")
	if !errors.Is(err, domain.ErrRuntimeNotFound) || !strings.Contains(err.Error(), "17, 18, 19") {
		t.Errorf("16.4 err = %v", err)
	}

	// 4. Unsupported distro (fedora-40)
	_, err = c.Resolve(ctx, domain.RuntimeRef{Engine: domain.Postgres, Version: "18.2"}, "amd64/fedora-40")
	if !errors.Is(err, domain.ErrUnsupportedDistro) {
		t.Errorf("fedora err = %v", err)
	}

	// 5. Bad InRelease signature
	mode = "bad_sig"
	_, err = newClient().Resolve(ctx, domain.RuntimeRef{Engine: domain.Postgres, Version: "18.2"}, "amd64/ubuntu-26.04")
	if !errors.Is(err, domain.ErrSignatureInvalid) {
		t.Errorf("bad_sig err = %v, want ErrSignatureInvalid", err)
	}

	// 6. Tampered Packages.gz (hash mismatch vs signed InRelease)
	mode = "tamper_pkgs"
	_, err = newClient().Resolve(ctx, domain.RuntimeRef{Engine: domain.Postgres, Version: "18.2"}, "amd64/ubuntu-26.04")
	if !errors.Is(err, domain.ErrSignatureInvalid) {
		t.Errorf("tamper_pkgs err = %v, want ErrSignatureInvalid", err)
	}

	// 7. Unreachable upstream
	srv.Close()
	_, err = newClient().Resolve(ctx, domain.RuntimeRef{Engine: domain.Postgres, Version: "18.2"}, "amd64/ubuntu-26.04")
	if !errors.Is(err, domain.ErrUpstreamUnreachable) {
		t.Errorf("unreachable err = %v, want ErrUpstreamUnreachable", err)
	}
}
