package upstream_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/upstream"
)

func pkgStanzaDeps(pkg, ver, depends, filename string, content []byte) string {
	depLine := ""
	if depends != "" {
		depLine = "Depends: " + depends + "\n"
	}
	return fmt.Sprintf("Package: %s\nVersion: %s\nArchitecture: amd64\n%sFilename: %s\nSize: %d\nSHA256: %s\n\n",
		pkg, ver, depLine, filename, len(content), sha256Hex(content))
}

func TestPGDG_拡張パッケージをバージョン制約とPostGIS依存を含めて解決する(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	ent, fpr := generateTestEntity(t, "pgdg", now.Add(-time.Hour), 0)

	bSrv186 := []byte("srv186")
	bSrv187 := []byte("srv187")
	bVecOld := []byte("vec-old")
	bVecNew := []byte("vec-new")
	bCronOld := []byte("cron-old")
	bCronNew := []byte("cron-new")
	bPostgis := []byte("postgis")
	bPostgisScripts := []byte("postgis-scripts")
	bGeosC := []byte("geos-c")
	bGeos := []byte("geos3151")
	bProj := []byte("proj25")
	bProjData := []byte("proj-data")
	bTimescale := []byte("timescaledb")

	primaryPkgs := strings.Join([]string{
		pkgStanzaDeps("postgresql-18", "18.7-1.pgdg24.04+5", "libc6 (>= 2.38)", "pool/main/p/postgresql-18/postgresql-18_18.7-1.pgdg24.04+5_amd64.deb", bSrv187),
		pkgStanzaDeps("postgresql-18", "18.6-1.pgdg24.04+2", "libc6 (>= 2.38)", "pool/main/p/postgresql-18/postgresql-18_18.6-1.pgdg24.04+2_amd64.deb", bSrv186),
		// pgvector: newer requires >> 18.7, older only requires postgresql-18
		pkgStanzaDeps("postgresql-18-pgvector", "0.8.7-2.pgdg24.04+1", "postgresql-18 (>> 18.7), libc6 (>= 2.38)", "pool/main/p/pgvector/postgresql-18-pgvector_0.8.7-2_amd64.deb", bVecNew),
		pkgStanzaDeps("postgresql-18-pgvector", "0.8.7-1.pgdg24.04+1", "postgresql-18, libc6 (>= 2.38)", "pool/main/p/pgvector/postgresql-18-pgvector_0.8.7-1_amd64.deb", bVecOld),
		// pg_cron: only >> 18.7 in primary, older in archive
		pkgStanzaDeps("postgresql-18-cron", "1.6.8-2.pgdg24.04+1", "postgresql-18 (>> 18.7), libc6 (>= 2.38)", "pool/main/p/pg-cron/postgresql-18-cron_1.6.8-2_amd64.deb", bCronNew),
		// pgaudit: ONLY >> 18.7 anywhere -> fails cleanly on 18.6
		pkgStanzaDeps("postgresql-18-pgaudit", "18.1-1.pgdg24.04+1", "postgresql-18 (>> 18.7), libc6 (>= 2.14)", "pool/main/p/pgaudit/postgresql-18-pgaudit_18.1-1_amd64.deb", bCronNew),
		// postgis + PGDG-hosted GEOS & PROJ deps
		pkgStanzaDeps("postgresql-18-postgis-3", "3.7.0+dfsg-2.pgdg24.04+1", "postgresql-18, postgresql-18-postgis-3-scripts, libgeos-c1t64 (>= 3.15.0), libproj25 (>= 7.1.0), libgdal39 (>= 3.7.0), libsfcgal2 (>= 2.3.0), libjson-c5 (>= 0.15)", "pool/main/p/postgis/postgresql-18-postgis-3_3.7.0-2_amd64.deb", bPostgis),
		pkgStanzaDeps("postgresql-18-postgis-3-scripts", "3.7.0+dfsg-2.pgdg24.04+1", "", "pool/main/p/postgis/postgresql-18-postgis-3-scripts_3.7.0-2_all.deb", bPostgisScripts),
		pkgStanzaDeps("libgeos-c1t64", "3.15.1-1.pgdg24.04+1", "libc6 (>= 2.32), libgeos3.15.1 (>= 3.15.0)", "pool/main/g/geos/libgeos-c1t64_3.15.1-1_amd64.deb", bGeosC),
		pkgStanzaDeps("libgeos3.15.1", "3.15.1-1.pgdg24.04+1", "libc6 (>= 2.38)", "pool/main/g/geos/libgeos3.15.1_3.15.1-1_amd64.deb", bGeos),
		pkgStanzaDeps("libproj25", "9.9.0-1.pgdg24.04+1", "proj-data (>= 9.9.0-1.pgdg24.04+1), libc6 (>= 2.38)", "pool/main/p/proj/libproj25_9.9.0-1_amd64.deb", bProj),
		pkgStanzaDeps("proj-data", "9.9.0-1.pgdg24.04+1", "", "pool/main/p/proj/proj-data_9.9.0-1_all.deb", bProjData),
		// timescaledb present on 18, absent on 19
		pkgStanzaDeps("postgresql-18-timescaledb", "2.32.0+dfsg-2.pgdg24.04+1", "postgresql-18 (>> 18.7), libc6 (>= 2.38)", "pool/main/t/timescaledb/postgresql-18-timescaledb_2.32.0_amd64.deb", bTimescale),
		pkgStanzaDeps("postgresql-19", "19.0-2.pgdg24.04+1", "libc6 (>= 2.38)", "pool/main/p/postgresql-19/postgresql-19_19.0-2_amd64.deb", bSrv187),
		pkgStanzaDeps("postgresql-19-pgvector", "0.8.7-2.pgdg24.04+1", "postgresql-19 (>> 19.0)", "pool/main/p/pgvector/postgresql-19-pgvector_0.8.7-2_amd64.deb", bVecNew),
	}, "")
	primaryGZ := gzipBytes(t, []byte(primaryPkgs))
	primaryInRel := makeInRelease(t, ent, "noble-pgdg", map[string][]byte{
		"main/binary-amd64/Packages.gz": primaryGZ,
	})

	archivePkgs := pkgStanzaDeps("postgresql-18-cron", "1.6.8-1.pgdg24.04+2", "postgresql-18, libc6 (>= 2.38)", "pool/main/p/pg-cron/postgresql-18-cron_1.6.8-1+2_amd64.deb", bCronOld)
	archiveInRel := makeInRelease(t, ent, "noble-pgdg-archive", map[string][]byte{
		"main/binary-amd64/Packages": []byte(archivePkgs),
	})

	primarySrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/dists/noble-pgdg/InRelease":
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

	ctx := context.Background()
	pg186 := domain.RuntimeRef{Engine: domain.Postgres, Version: "18.6"}
	pg187 := domain.RuntimeRef{Engine: domain.Postgres, Version: "18.7"}
	pg190 := domain.RuntimeRef{Engine: domain.Postgres, Version: "19.0"}

	// 18.7 picks newer 0.8.7-2 because 18.7-1.pgdg24.04+5 >> 18.7.
	arts187, ver187, err := client.ResolveExtension(ctx, pg187, "vector", "amd64/ubuntu-24.04")
	if err != nil {
		t.Fatalf("ResolveExtension 18.7 pgvector: %v", err)
	}
	if ver187 != "0.8.7-2.pgdg24.04+1" || len(arts187) != 1 || !strings.HasSuffix(arts187[0].URL, "0.8.7-2_amd64.deb") {
		t.Fatalf("18.7 pgvector = (%q, %+v)", ver187, arts187)
	}

	// 18.6 picks 0.8.7-1 (because 18.6 < 18.7) and falls back to archive for pg_cron.
	arts186, ver186, err := client.ResolveExtension(ctx, pg186, "pgvector", "amd64/ubuntu-24.04")
	if err != nil || ver186 != "0.8.7-1.pgdg24.04+1" || len(arts186) != 1 {
		t.Fatalf("18.6 pgvector = (%q, %+v, %v)", ver186, arts186, err)
	}
	cron186, cronVer, err := client.ResolveExtension(ctx, pg186, "pg_cron", "amd64/ubuntu-24.04")
	if err != nil || cronVer != "1.6.8-1.pgdg24.04+2" || len(cron186) != 1 {
		t.Fatalf("18.6 pg_cron = (%q, %+v, %v)", cronVer, cron186, err)
	}

	// pgaudit only has >> 18.7 -> 18.6 returns explicit constraint error.
	_, _, err = client.ResolveExtension(ctx, pg186, "pgaudit", "amd64/ubuntu-24.04")
	if !errors.Is(err, domain.ErrExtensionNotFound) {
		t.Fatalf("expected ErrExtensionNotFound for pgaudit on 18.6, got %v", err)
	}
	if err == nil || !strings.Contains(err.Error(), "18.7") {
		t.Fatalf("expected constraint reason mentioning 18.7, got %v", err)
	}

	// postgis resolves postgis-3, postgis-3-scripts, libgeos-c1t64, libgeos3.15.1, libproj25, proj-data (6 artifacts).
	pgisArts, pgisVer, err := client.ResolveExtension(ctx, pg187, "postgis", "amd64/ubuntu-24.04")
	if err != nil {
		t.Fatalf("ResolveExtension postgis: %v", err)
	}
	if pgisVer != "3.7.0+dfsg-2.pgdg24.04+1" || len(pgisArts) != 6 {
		t.Fatalf("postgis = (%q, len=%d, %+v)", pgisVer, len(pgisArts), pgisArts)
	}

	// timescaledb is absent on PG 19 -> clean error.
	_, _, err = client.ResolveExtension(ctx, pg190, "timescaledb", "amd64/ubuntu-24.04")
	if !errors.Is(err, domain.ErrExtensionNotFound) {
		t.Fatalf("expected ErrExtensionNotFound for timescaledb on 19.0, got %v", err)
	}

	// AvailableExtensions on 18.6 shows pgvector/pg_cron/postgis compatible, pgaudit incompatible with reason.
	rep := client.AvailableExtensions(ctx, pg186, []string{"amd64/ubuntu-24.04"})
	byName := map[string]domain.AvailableExtension{}
	for _, it := range rep.Items {
		byName[it.Name] = it
	}
	if !byName["pgvector"].Compatible || byName["pgvector"].Version != "0.8.7-1.pgdg24.04+1" {
		t.Fatalf("available pgvector = %+v", byName["pgvector"])
	}
	if byName["pgaudit"].Compatible || !strings.Contains(byName["pgaudit"].Reason, "18.7") {
		t.Fatalf("available pgaudit = %+v", byName["pgaudit"])
	}
	if !byName["pg_cron"].Preload {
		t.Fatalf("pg_cron should have Preload=true: %+v", byName["pg_cron"])
	}

	// Major-only lookup ("18") works for AvailableExtensions and ResolveExtension.
	pg18Major := domain.RuntimeRef{Engine: domain.Postgres, Version: "18"}
	majorArts, majorVer, err := client.ResolveExtension(ctx, pg18Major, "pgvector", "amd64/ubuntu-24.04")
	if err != nil || majorVer != "0.8.7-2.pgdg24.04+1" || len(majorArts) != 1 {
		t.Fatalf("major-only ResolveExtension = (%q, %+v, %v)", majorVer, majorArts, err)
	}
	majorRep := client.AvailableExtensions(ctx, pg18Major, []string{"amd64/ubuntu-24.04", "amd64/ubuntu-24.04"})
	if len(majorRep.Items) == 0 || len(majorRep.Warnings) != 0 {
		t.Fatalf("majorRep = %+v", majorRep)
	}
}

func TestPGDG_拡張解決のエラー境界と制約演算子(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	ent, fpr := generateTestEntity(t, "pgdg", now.Add(-time.Hour), 0)
	dummy := []byte("deb")
	primaryPkgs := strings.Join([]string{
		pkgStanzaDeps("postgresql-18", "18.7-1.pgdg24.04+5", "", "pool/p18.deb", dummy),
		// Exercise =, <=, <<, >= constraints in Depends
		pkgStanzaDeps("postgresql-18-hypopg", "1.4.5-2.pgdg24.04+1", "postgresql-18 (= 18.7-1.pgdg24.04+5), postgresql-18 (<= 19.0), postgresql-18 (<< 19.0), postgresql-18 (>= 18.0)", "pool/hypopg.deb", dummy),
		pkgStanzaDeps("postgresql-18-repack", "1.5.3-1.pgdg24.04+1", "postgresql-18 (<< 18.7) | postgresql-18 (>= 99.0)", "pool/repack.deb", dummy),
		// PostGIS missing libgeos-c1t64 dependency
		pkgStanzaDeps("postgresql-18-postgis-3", "3.7.0+dfsg-2.pgdg24.04+1", "postgresql-18, postgresql-18-postgis-3-scripts, libgeos-c1t64 (>= 3.15.0)", "pool/pgis.deb", dummy),
		pkgStanzaDeps("postgresql-18-postgis-3-scripts", "3.7.0+dfsg-2.pgdg24.04+1", "", "pool/pgis-scripts.deb", dummy),
	}, "")
	primaryGZ := gzipBytes(t, []byte(primaryPkgs))
	primaryInRel := makeInRelease(t, ent, "noble-pgdg", map[string][]byte{"main/binary-amd64/Packages.gz": primaryGZ})

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/dists/noble-pgdg/InRelease":
			_, _ = w.Write(primaryInRel)
		case "/dists/noble-pgdg/main/binary-amd64/Packages.gz":
			_, _ = w.Write(primaryGZ)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := &upstream.PGDGClient{
		PrimaryBase:     srv.URL,
		ArchiveBase:     srv.URL + "/missing",
		HTTP:            srv.Client(),
		Keyring:         openpgp.EntityList{ent},
		Fingerprints:    []string{fpr},
		SupportedMajors: []string{"17", "18", "19"},
		TTL:             10 * time.Minute,
		Now:             time.Now,
	}
	ctx := context.Background()
	pg187 := domain.RuntimeRef{Engine: domain.Postgres, Version: "18.7"}

	if _, _, err := client.ResolveExtension(ctx, domain.RuntimeRef{Engine: domain.MySQL, Version: "8.4.13"}, "pgvector", "amd64/ubuntu-24.04"); !errors.Is(err, domain.ErrRuntimeNotFound) {
		t.Fatalf("expected ErrRuntimeNotFound for MySQL, got %v", err)
	}
	if _, _, err := client.ResolveExtension(ctx, pg187, "unknown", "amd64/ubuntu-24.04"); !errors.Is(err, domain.ErrExtensionNotFound) {
		t.Fatalf("expected ErrExtensionNotFound, got %v", err)
	}
	if _, _, err := client.ResolveExtension(ctx, domain.RuntimeRef{Engine: domain.Postgres, Version: "15.0"}, "pgvector", "amd64/ubuntu-24.04"); !errors.Is(err, domain.ErrRuntimeNotFound) {
		t.Fatalf("expected ErrRuntimeNotFound for PG 15, got %v", err)
	}
	if _, _, err := client.ResolveExtension(ctx, pg187, "pgvector", "amd64"); !errors.Is(err, domain.ErrUnsupportedDistro) {
		t.Fatalf("expected ErrUnsupportedDistro for empty distro, got %v", err)
	}
	if _, _, err := client.ResolveExtension(ctx, pg187, "pgvector", "amd64/centos-9"); !errors.Is(err, domain.ErrUnsupportedDistro) {
		t.Fatalf("expected ErrUnsupportedDistro for centos-9, got %v", err)
	}
	if _, ver, err := client.ResolveExtension(ctx, pg187, "hypopg", "amd64/ubuntu-24.04"); err != nil || ver == "" {
		t.Fatalf("expected hypopg with =/<= /<< / >= constraints to succeed, got (%q, %v)", ver, err)
	}
	if _, _, err := client.ResolveExtension(ctx, pg187, "pg_repack", "amd64/ubuntu-24.04"); !errors.Is(err, domain.ErrExtensionNotFound) {
		t.Fatalf("expected ErrExtensionNotFound for unsatisfiable << 18.7, got %v", err)
	}
	if _, _, err := client.ResolveExtension(ctx, pg187, "postgis", "amd64/ubuntu-24.04"); !errors.Is(err, domain.ErrExtensionNotFound) {
		t.Fatalf("expected ErrExtensionNotFound for missing libgeos-c1t64, got %v", err)
	}

	// Upstream unreachable -> AvailableExtensions records Warnings and UpstreamErrors.
	badClient := &upstream.PGDGClient{
		PrimaryBase:     "http://127.0.0.1:1",
		ArchiveBase:     "http://127.0.0.1:1",
		HTTP:            &http.Client{Timeout: 100 * time.Millisecond},
		Keyring:         openpgp.EntityList{ent},
		Fingerprints:    []string{fpr},
		SupportedMajors: []string{"18"},
	}
	badRep := badClient.AvailableExtensions(ctx, pg187, []string{"amd64/ubuntu-24.04"})
	if len(badRep.UpstreamErrors) != 1 || len(badRep.Warnings) != 1 {
		t.Fatalf("expected 1 upstream error & warning, got %+v", badRep)
	}
	if emptyRep := badClient.AvailableExtensions(ctx, pg187, nil); len(emptyRep.Items) != 0 {
		t.Fatalf("expected empty report for no platforms, got %+v", emptyRep)
	}
}

func TestCatalog_拡張の解決はRaftとピア転送とPGDGを順に参照する(t *testing.T) {
	ctx := context.Background()
	ref := domain.RuntimeRef{Engine: domain.Postgres, Version: "18.7"}
	art := []domain.Artifact{{URL: "https://apt.postgresql.org/ext.deb", SHA256: strings.Repeat("a", 64), Size: 10}}

	// 1. ClusterExtensionArtifacts hit
	c1 := &upstream.Catalog{
		ClusterExtensionArtifacts: func(r domain.RuntimeRef, ext, p string) ([]domain.Artifact, bool) {
			if r == ref && ext == "pgvector" && p == "amd64/ubuntu-24.04" {
				return art, true
			}
			return nil, false
		},
	}
	got, _, err := c1.ResolveExtension(ctx, ref, "pgvector", "amd64/ubuntu-24.04")
	if err != nil || len(got) != 1 {
		t.Fatalf("ClusterExtensionArtifacts hit = (%+v, %v)", got, err)
	}

	// 2. Follower PeerResolveExtension
	c2 := &upstream.Catalog{
		IsLeader: func() bool { return false },
		PeerResolveExtension: func(_ context.Context, r domain.RuntimeRef, ext, p string) ([]domain.Artifact, string, error) {
			return art, "0.8.7", nil
		},
	}
	got, ver, err := c2.ResolveExtension(ctx, ref, "pgvector", "amd64/ubuntu-24.04")
	if err != nil || ver != "0.8.7" || len(got) != 1 {
		t.Fatalf("PeerResolveExtension = (%+v, %q, %v)", got, ver, err)
	}

	// 3. Nil PGDG fallback and non-nil PGDG delegation
	c3 := &upstream.Catalog{}
	if _, _, err := c3.ResolveExtension(ctx, ref, "pgvector", "amd64/ubuntu-24.04"); !errors.Is(err, domain.ErrExtensionNotFound) {
		t.Fatalf("expected ErrExtensionNotFound, got %v", err)
	}
	if rep := c3.AvailableExtensions(ctx, ref, []string{"amd64/ubuntu-24.04"}); len(rep.Items) != 0 {
		t.Fatalf("expected empty report when PGDG is nil, got %+v", rep)
	}
	pgdg, _ := upstream.NewPGDGClient(nil, []string{"18"})
	pgdg.PrimaryBase = "http://127.0.0.1:1"
	pgdg.ArchiveBase = "http://127.0.0.1:1"
	pgdg.HTTP = &http.Client{Timeout: 50 * time.Millisecond}
	c4 := &upstream.Catalog{PGDG: pgdg}
	if rep := c4.AvailableExtensions(ctx, ref, []string{"amd64/ubuntu-24.04"}); len(rep.UpstreamErrors) == 0 {
		t.Fatalf("expected upstream error via Catalog.AvailableExtensions, got %+v", rep)
	}
	if _, _, err := c4.ResolveExtension(ctx, ref, "pgvector", "amd64/ubuntu-24.04"); !errors.Is(err, domain.ErrUpstreamUnreachable) {
		t.Fatalf("expected ErrUpstreamUnreachable via Catalog.ResolveExtension, got %v", err)
	}

	// PostGIS OR dependency fallback: picks second candidate when first is absent from PGDG,
	// and skips second when first was already picked.
	ent, fpr := generateTestEntity(t, "pgdg-or", time.Now().UTC().Add(-time.Hour), 0)
	orPkgs := strings.Join([]string{
		pkgStanzaDeps("postgresql-18", "18.7-1.pgdg24.04+1", "libc6", "pool/main/p/postgresql-18/p18.deb", []byte("srv")),
		pkgStanzaDeps("postgresql-18-postgis-3", "3.5.3-1.pgdg24.04+1", "postgresql-18 (>= 18.7), libgeos-c1t64 (>= 3.15.0) | libgeos-c1v5 (>= 3.12.0)", "pool/main/p/postgis/postgis.deb", []byte("pgis")),
		pkgStanzaDeps("postgresql-18-postgis-3-scripts", "3.5.3-1.pgdg24.04+1", "libgeos-c1t64 | libgeos-c1v5", "pool/main/p/postgis/scripts.deb", []byte("scr")),
		pkgStanzaDeps("libgeos-c1v5", "3.15.1-1.pgdg24.04+1", "libc6", "pool/main/g/geos/geos.deb", []byte("geos")),
	}, "")
	orInRel := makeInRelease(t, ent, "noble-pgdg", map[string][]byte{
		"main/binary-amd64/Packages": []byte(orPkgs),
	})
	orSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/InRelease") {
			_, _ = w.Write(orInRel)
			return
		}
		_, _ = w.Write([]byte(orPkgs))
	}))
	defer orSrv.Close()
	pgdgOR := &upstream.PGDGClient{
		PrimaryBase:     orSrv.URL,
		ArchiveBase:     orSrv.URL,
		HTTP:            orSrv.Client(),
		Keyring:         openpgp.EntityList{ent},
		Fingerprints:    []string{fpr},
		SupportedMajors: []string{"18"},
		TTL:             10 * time.Minute,
		Now:             time.Now,
	}
	arts, _, err := pgdgOR.ResolveExtension(ctx, ref, "postgis", "amd64/ubuntu-24.04")
	if err != nil {
		t.Fatalf("PostGIS OR dep resolve: %v", err)
	}
	if len(arts) != 3 {
		t.Fatalf("expected 3 artifacts (postgis-3, scripts, libgeos-c1v5), got %d: %+v", len(arts), arts)
	}

	// OR dependency constraint for postgresql-18 (e.g. >= 18.7 | << 18.6) uses OR semantics.
	altPkgs := strings.Join([]string{
		pkgStanzaDeps("postgresql-18", "18.5-1.pgdg24.04+1", "libc6", "pool/main/p/postgresql-18/p185.deb", []byte("s185")),
		pkgStanzaDeps("postgresql-18", "18.6-1.pgdg24.04+1", "libc6", "pool/main/p/postgresql-18/p186.deb", []byte("s186")),
		pkgStanzaDeps("postgresql-18-pgvector", "0.8.2-1.pgdg24.04+1", "postgresql-18 (>= 18.7) | postgresql-18 (<< 18.6)", "pool/main/p/pgvector/v.deb", []byte("vec")),
	}, "")
	altInRel := makeInRelease(t, ent, "noble-pgdg", map[string][]byte{
		"main/binary-amd64/Packages": []byte(altPkgs),
	})
	altSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/InRelease") {
			_, _ = w.Write(altInRel)
			return
		}
		_, _ = w.Write([]byte(altPkgs))
	}))
	defer altSrv.Close()
	pgdgAlt := &upstream.PGDGClient{
		PrimaryBase:     altSrv.URL,
		ArchiveBase:     altSrv.URL,
		HTTP:            altSrv.Client(),
		Keyring:         openpgp.EntityList{ent},
		Fingerprints:    []string{fpr},
		SupportedMajors: []string{"18"},
		TTL:             10 * time.Minute,
		Now:             time.Now,
	}
	if _, _, err := pgdgAlt.ResolveExtension(ctx, domain.RuntimeRef{Engine: domain.Postgres, Version: "18.5"}, "pgvector", "amd64/ubuntu-24.04"); err != nil {
		t.Fatalf("expected OR constraint (>= 18.7 | << 18.6) to match 18.5: %v", err)
	}
	if _, _, err := pgdgAlt.ResolveExtension(ctx, domain.RuntimeRef{Engine: domain.Postgres, Version: "18.6"}, "pgvector", "amd64/ubuntu-24.04"); !errors.Is(err, domain.ErrExtensionNotFound) {
		t.Fatalf("expected 18.6 to fail OR constraint (>= 18.7 | << 18.6), got %v", err)
	}
}
