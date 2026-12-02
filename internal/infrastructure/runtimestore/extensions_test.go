package runtimestore_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/runtimestore"
)

type fakeExtRunner struct {
	unpack map[string]func(dir string) error
}

func (f fakeExtRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	if name == "dpkg-deb" && len(args) == 3 && args[0] == "-x" {
		if fn, ok := f.unpack[args[1]]; ok {
			return nil, fn(args[2])
		}
	}
	return nil, nil
}

func makeInstalledRuntime(t *testing.T, dir string, ref domain.RuntimeRef) string {
	t.Helper()
	rt := filepath.Join(dir, string(ref.Engine), ref.Version)
	if err := os.MkdirAll(filepath.Join(rt, "usr/share/postgresql/18/extension"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(rt, "usr/lib/postgresql/18/lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rt, ".db-branch-runtime"), []byte(ref.String()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return rt
}

func makeDebFile(t *testing.T, path string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte("!<arch>\nfake-deb"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestStore_拡張の導入一覧削除と共有ファイル保護を行う(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	ref := domain.RuntimeRef{Engine: domain.Postgres, Version: "18.7"}

	debVec := makeDebFile(t, filepath.Join(t.TempDir(), "vec.deb"))
	debHyp := makeDebFile(t, filepath.Join(t.TempDir(), "hyp.deb"))

	runner := fakeExtRunner{
		unpack: map[string]func(string) error{
			debVec: func(staging string) error {
				_ = os.MkdirAll(filepath.Join(staging, "usr/lib/postgresql/18/lib"), 0o755)
				_ = os.MkdirAll(filepath.Join(staging, "usr/share/postgresql/18/extension"), 0o755)
				_ = os.WriteFile(filepath.Join(staging, "usr/lib/postgresql/18/lib/vector.so"), []byte("so"), 0o644)
				_ = os.WriteFile(filepath.Join(staging, "usr/share/postgresql/18/extension/vector.control"), []byte("default_version='0.8.7'\n"), 0o644)
				_ = os.Symlink("vector.control", filepath.Join(staging, "usr/share/postgresql/18/extension/vector-alias.control"))
				_ = os.WriteFile(filepath.Join(staging, "usr/lib/postgresql/18/lib/shared.so"), []byte("shared"), 0o644)
				return nil
			},
			debHyp: func(staging string) error {
				_ = os.MkdirAll(filepath.Join(staging, "usr/lib/postgresql/18/lib"), 0o755)
				_ = os.WriteFile(filepath.Join(staging, "usr/lib/postgresql/18/lib/hypopg.so"), []byte("hyp"), 0o644)
				_ = os.WriteFile(filepath.Join(staging, "usr/lib/postgresql/18/lib/shared.so"), []byte("shared"), 0o644)
				return nil
			},
		},
	}

	var fixupCalled bool
	var checkCalled bool
	store := runtimestore.Store{
		Dir: dir,
		Run: runner,
		ExtFixups: map[domain.Engine]func(context.Context, domain.RuntimeRef, domain.InstalledExtension, string, string) error{
			domain.Postgres: func(_ context.Context, _ domain.RuntimeRef, ext domain.InstalledExtension, staging, _ string) error {
				fixupCalled = true
				if ext.Name == "pgvector" {
					_ = os.WriteFile(filepath.Join(staging, "usr/share/postgresql/18/extension/fixed.txt"), []byte("ok"), 0o644)
				}
				return nil
			},
		},
		ExtCheck: func(_ context.Context, _ domain.RuntimeRef, staging, _ string) error {
			checkCalled = true
			return nil
		},
	}

	// Missing runtime -> ErrRuntimeNotInstalled.
	vecExt := domain.InstalledExtension{Name: "pgvector", Version: "0.8.7-1", SQLNames: []string{"vector"}}
	if err := store.InstallExtension(ctx, ref, vecExt, []string{debVec}); !errors.Is(err, domain.ErrRuntimeNotInstalled) {
		t.Fatalf("expected ErrRuntimeNotInstalled, got %v", err)
	}

	rtDir := makeInstalledRuntime(t, dir, ref)

	// Install pgvector and hypopg (sharing shared.so).
	if err := store.InstallExtension(ctx, ref, vecExt, []string{debVec}); err != nil {
		t.Fatalf("InstallExtension pgvector: %v", err)
	}
	if !fixupCalled || !checkCalled {
		t.Fatalf("expected ExtFixups (%v) and ExtCheck (%v) to run", fixupCalled, checkCalled)
	}
	if ok, err := store.HasExtension(ctx, ref, "pgvector"); err != nil || !ok {
		t.Fatalf("HasExtension(pgvector) = (%v, %v)", ok, err)
	}
	// Duplicate install -> ErrExtensionInstalled.
	if err := store.InstallExtension(ctx, ref, vecExt, []string{debVec}); !errors.Is(err, domain.ErrExtensionInstalled) {
		t.Fatalf("expected ErrExtensionInstalled, got %v", err)
	}

	hypExt := domain.InstalledExtension{Name: "hypopg", Version: "1.4.5-1", SQLNames: []string{"hypopg"}}
	if err := store.InstallExtension(ctx, ref, hypExt, []string{debHyp}); err != nil {
		t.Fatalf("InstallExtension hypopg: %v", err)
	}
	list, err := store.ListExtensions(ctx, ref)
	if err != nil || len(list) != 2 || list[0].Name != "hypopg" || list[1].Name != "pgvector" {
		t.Fatalf("ListExtensions = (%+v, %v)", list, err)
	}

	// Removing pgvector deletes vector.so + symlink + fixed.txt, keeps shared.so because hypopg still references it.
	if err := store.RemoveExtension(ctx, ref, "pgvector"); err != nil {
		t.Fatalf("RemoveExtension pgvector: %v", err)
	}
	// Removing hypopg deletes shared.so and prunes empty parent directories.
	if err := store.RemoveExtension(ctx, ref, "hypopg"); err != nil {
		t.Fatalf("RemoveExtension hypopg: %v", err)
	}
	if _, err := os.Stat(filepath.Join(rtDir, "usr/lib/postgresql/18/lib/vector.so")); !os.IsNotExist(err) {
		t.Fatalf("vector.so should be deleted, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(rtDir, "usr/lib/postgresql/18/lib/shared.so")); !os.IsNotExist(err) {
		t.Fatalf("shared.so should be deleted once last extension is removed, stat err=%v", err)
	}
	if err := store.RemoveExtension(ctx, ref, "pgvector"); !errors.Is(err, domain.ErrExtensionNotInstalled) {
		t.Fatalf("expected ErrExtensionNotInstalled, got %v", err)
	}
}

func TestStore_拡張の互換性チェック失敗時はランタイムを汚さず戻す(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	ref := domain.RuntimeRef{Engine: domain.Postgres, Version: "18.6"}
	rtDir := makeInstalledRuntime(t, dir, ref)
	deb := makeDebFile(t, filepath.Join(t.TempDir(), "bad.deb"))

	store := runtimestore.Store{
		Dir: dir,
		Run: fakeExtRunner{unpack: map[string]func(string) error{
			deb: func(staging string) error {
				_ = os.MkdirAll(filepath.Join(staging, "usr/lib/postgresql/18/lib"), 0o755)
				return os.WriteFile(filepath.Join(staging, "usr/lib/postgresql/18/lib/bad.so"), []byte("elf"), 0o644)
			},
		}},
		ExtCheck: func(_ context.Context, r domain.RuntimeRef, _, _ string) error {
			return &domain.RuntimeIncompatibleError{Runtime: r, Issues: []domain.CompatIssue{{Kind: domain.CompatMissingSymbol, Required: "heap_datum_check"}}}
		},
	}

	err := store.InstallExtension(ctx, ref, domain.InstalledExtension{Name: "postgis", Version: "3.7.0"}, []string{deb})
	if !errors.Is(err, domain.ErrRuntimeIncompatible) {
		t.Fatalf("expected ErrRuntimeIncompatible, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(rtDir, "usr/lib/postgresql/18/lib/bad.so")); !os.IsNotExist(statErr) {
		t.Fatalf("bad.so must not be committed on ExtCheck failure")
	}
	if ok, _ := store.HasExtension(ctx, ref, "postgis"); ok {
		t.Fatal("postgis must not be marked installed")
	}
}

func TestStore_拡張のエラー処理と異常系(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	ref := domain.RuntimeRef{Engine: domain.Postgres, Version: "18.7"}

	store := runtimestore.Store{
		Dir: dir,
		Run: fakeExtRunner{},
	}

	if ok, err := store.HasExtension(ctx, ref, "pgvector"); ok || err != nil {
		t.Fatalf("HasExtension missing runtime = (%v, %v)", ok, err)
	}
	if _, err := store.ListExtensions(ctx, ref); !errors.Is(err, domain.ErrRuntimeNotInstalled) {
		t.Fatalf("ListExtensions missing runtime = %v", err)
	}
	if err := store.RemoveExtension(ctx, ref, "pgvector"); !errors.Is(err, domain.ErrRuntimeNotInstalled) {
		t.Fatalf("RemoveExtension missing runtime = %v", err)
	}

	rtDir := makeInstalledRuntime(t, dir, ref)
	if _, err := store.HasExtension(ctx, ref, "../bad"); !errors.Is(err, domain.ErrInvalidExtension) {
		t.Fatalf("HasExtension invalid = %v", err)
	}
	if err := store.InstallExtension(ctx, ref, domain.InstalledExtension{Name: "../bad"}, nil); !errors.Is(err, domain.ErrInvalidExtension) {
		t.Fatalf("InstallExtension invalid = %v", err)
	}
	if err := store.RemoveExtension(ctx, ref, "../bad"); !errors.Is(err, domain.ErrInvalidExtension) {
		t.Fatalf("RemoveExtension invalid = %v", err)
	}

	// Empty list before any manifest exists.
	if list, err := store.ListExtensions(ctx, ref); err != nil || len(list) != 0 {
		t.Fatalf("empty ListExtensions = (%+v, %v)", list, err)
	}

	// Non-JSON / corrupt manifest files are ignored in ListExtensions; RemoveExtension rejects corrupt JSON.
	extDir := filepath.Join(rtDir, ".db-branch-extensions")
	_ = os.MkdirAll(extDir, 0o755)
	_ = os.WriteFile(filepath.Join(extDir, "note.txt"), []byte("ignore"), 0o644)
	_ = os.WriteFile(filepath.Join(extDir, "pgvector.json"), []byte("{bad"), 0o644)
	if list, err := store.ListExtensions(ctx, ref); err != nil || len(list) != 0 {
		t.Fatalf("ListExtensions with junk = (%+v, %v)", list, err)
	}
	if err := store.RemoveExtension(ctx, ref, "pgvector"); err == nil || errors.Is(err, domain.ErrExtensionNotInstalled) {
		t.Fatalf("expected corrupt manifest JSON error, got %v", err)
	}
	_ = os.Remove(filepath.Join(extDir, "pgvector.json"))
	if err := store.RemoveExtension(ctx, ref, "pgvector"); !errors.Is(err, domain.ErrExtensionNotInstalled) {
		t.Fatalf("expected ErrExtensionNotInstalled, got %v", err)
	}

	// Unpack error and fixup error.
	badDeb := makeDebFile(t, filepath.Join(t.TempDir(), "u.deb"))
	failStore := runtimestore.Store{
		Dir: dir,
		Run: fakeExtRunner{unpack: map[string]func(string) error{
			badDeb: func(string) error { return errors.New("unpack boom") },
		}},
	}
	if err := failStore.InstallExtension(ctx, ref, domain.InstalledExtension{Name: "pgvector"}, []string{badDeb}); err == nil {
		t.Fatal("expected unpack error")
	}

	fixFailStore := runtimestore.Store{
		Dir: dir,
		Run: fakeExtRunner{unpack: map[string]func(string) error{
			badDeb: func(staging string) error {
				_ = os.MkdirAll(filepath.Join(staging, "usr/lib"), 0o755)
				return os.WriteFile(filepath.Join(staging, "usr/lib/x.so"), []byte("x"), 0o644)
			},
		}},
		ExtFixups: map[domain.Engine]func(context.Context, domain.RuntimeRef, domain.InstalledExtension, string, string) error{
			domain.Postgres: func(context.Context, domain.RuntimeRef, domain.InstalledExtension, string, string) error {
				return errors.New("fixup boom")
			},
		},
	}
	if err := fixFailStore.InstallExtension(ctx, ref, domain.InstalledExtension{Name: "pgvector"}, []string{badDeb}); err == nil {
		t.Fatal("expected fixup error")
	}

	// Commit rollback & staging creation failure if directories are non-writable (only when non-root).
	if os.Geteuid() != 0 {
		roDeb := makeDebFile(t, filepath.Join(t.TempDir(), "ro.deb"))
		roStore := runtimestore.Store{
			Dir: dir,
			Run: fakeExtRunner{unpack: map[string]func(string) error{
				roDeb: func(staging string) error {
					_ = os.MkdirAll(filepath.Join(staging, "usr/share/postgresql/18/extension"), 0o755)
					_ = os.MkdirAll(filepath.Join(staging, "usr/lib/postgresql/18/lib/ro"), 0o755)
					_ = os.WriteFile(filepath.Join(staging, "usr/share/postgresql/18/extension/a.sql"), []byte("ok"), 0o644)
					return os.WriteFile(filepath.Join(staging, "usr/lib/postgresql/18/lib/ro/b.so"), []byte("fail"), 0o644)
				},
			}},
		}
		libDir := filepath.Join(rtDir, "usr/lib/postgresql/18/lib")
		_ = os.MkdirAll(libDir, 0o755)
		_ = os.Chmod(libDir, 0o555)
		if err := roStore.InstallExtension(ctx, ref, domain.InstalledExtension{Name: "pgvector"}, []string{roDeb}); err == nil {
			t.Fatal("expected commit error on read-only dir")
		}
		_ = os.Chmod(libDir, 0o755)
		if _, statErr := os.Stat(filepath.Join(rtDir, "usr/share/postgresql/18/extension/a.sql")); !os.IsNotExist(statErr) {
			t.Fatal("partial file a.sql should have been rolled back")
		}
		_ = os.Chmod(rtDir, 0o555)
		defer func() { _ = os.Chmod(rtDir, 0o755) }()
		if err := roStore.InstallExtension(ctx, ref, domain.InstalledExtension{Name: "pgvector"}, []string{roDeb}); err == nil {
			t.Fatal("expected staging mkdir error on read-only rtDir")
		}
	}
	// Rollback when commitStagingTree collides with a non-empty directory at dst (works even as root).
	colDeb := makeDebFile(t, filepath.Join(t.TempDir(), "col.deb"))
	colStore := runtimestore.Store{
		Dir: dir,
		Run: fakeExtRunner{unpack: map[string]func(string) error{
			colDeb: func(staging string) error {
				_ = os.MkdirAll(filepath.Join(staging, "usr/share/postgresql/18/extension"), 0o755)
				_ = os.WriteFile(filepath.Join(staging, "usr/share/postgresql/18/extension/a.sql"), []byte("ok"), 0o644)
				return os.WriteFile(filepath.Join(staging, "usr/share/postgresql/18/extension/collide"), []byte("fail"), 0o644)
			},
		}},
	}
	collideDir := filepath.Join(rtDir, "usr/share/postgresql/18/extension/collide/inner")
	_ = os.MkdirAll(collideDir, 0o755)
	if err := colStore.InstallExtension(ctx, ref, domain.InstalledExtension{Name: "pgvector"}, []string{colDeb}); err == nil {
		t.Fatal("expected commit collision error")
	}
	if _, statErr := os.Stat(filepath.Join(rtDir, "usr/share/postgresql/18/extension/a.sql")); !os.IsNotExist(statErr) {
		t.Fatal("a.sql should have been rolled back on collision")
	}
	_ = os.RemoveAll(filepath.Join(rtDir, "usr/share/postgresql/18/extension/collide"))

	// ListExtensions returns error if .db-branch-extensions is a file; InstallExtension also fails on MkdirAll.
	_ = os.Chmod(rtDir, 0o755)
	_ = os.RemoveAll(extDir)
	_ = os.WriteFile(extDir, []byte("not-a-dir"), 0o644)
	if _, err := store.ListExtensions(ctx, ref); err == nil {
		t.Fatal("expected error when .db-branch-extensions is a file")
	}
	okDeb := makeDebFile(t, filepath.Join(t.TempDir(), "ok.deb"))
	okStore := runtimestore.Store{
		Dir: dir,
		Run: fakeExtRunner{unpack: map[string]func(string) error{
			okDeb: func(staging string) error {
				_ = os.MkdirAll(filepath.Join(staging, "usr/share"), 0o755)
				return os.WriteFile(filepath.Join(staging, "usr/share/ok.txt"), []byte("1"), 0o644)
			},
		}},
	}
	if err := okStore.InstallExtension(ctx, ref, domain.InstalledExtension{Name: "hypopg"}, []string{okDeb}); err == nil {
		t.Fatal("expected MkdirAll failure when .db-branch-extensions is a file")
	}
	// Parent path is a file -> commitStagingTree MkdirAll fails cleanly.
	_ = os.Remove(extDir)
	_ = os.WriteFile(filepath.Join(rtDir, "usr/fileparent"), []byte("x"), 0o644)
	badParentDeb := makeDebFile(t, filepath.Join(t.TempDir(), "bp.deb"))
	bpStore := runtimestore.Store{
		Dir: dir,
		Run: fakeExtRunner{unpack: map[string]func(string) error{
			badParentDeb: func(staging string) error {
				_ = os.MkdirAll(filepath.Join(staging, "usr/fileparent/sub"), 0o755)
				return os.WriteFile(filepath.Join(staging, "usr/fileparent/sub/x.txt"), []byte("1"), 0o644)
			},
		}},
	}
	if err := bpStore.InstallExtension(ctx, ref, domain.InstalledExtension{Name: "hypopg"}, []string{badParentDeb}); err == nil {
		t.Fatal("expected commitStagingTree MkdirAll error")
	}
	if os.Geteuid() != 0 {
		_ = os.MkdirAll(extDir, 0o755)
		_ = os.WriteFile(filepath.Join(extDir, "hypopg.json"), []byte(`{"name":"hypopg"}`), 0o644)
		_ = os.Chmod(extDir, 0o555)
		defer func() { _ = os.Chmod(extDir, 0o755) }()
		if err := store.RemoveExtension(ctx, ref, "hypopg"); err == nil {
			t.Fatal("expected RemoveExtension error on read-only extDir")
		}
		if err := okStore.InstallExtension(ctx, ref, domain.InstalledExtension{Name: "pg_cron"}, []string{okDeb}); err == nil {
			t.Fatal("expected WriteFile error on read-only extDir")
		}
		if _, err := os.Stat(filepath.Join(rtDir, "usr/lib/postgresql/18/lib/hypopg.so")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected unpacked file rolled back after manifest failure, stat err = %v", err)
		}
		// Corrupt JSON manifest or invalid RemoveExtension/InstallExtension name fails or skips safely.
		_ = os.Chmod(extDir, 0o755)
		_ = os.WriteFile(filepath.Join(extDir, "bad.json"), []byte("{not-json"), 0o644)
		if _, err := store.ListExtensions(ctx, ref); err != nil {
			t.Fatalf("ListExtensions should skip corrupt manifest: %v", err)
		}
		if err := store.RemoveExtension(ctx, ref, "INVALID!"); !errors.Is(err, domain.ErrInvalidExtension) {
			t.Fatalf("RemoveExtension invalid name = %v", err)
		}
		if _, err := store.HasExtension(ctx, ref, "INVALID!"); !errors.Is(err, domain.ErrInvalidExtension) {
			t.Fatalf("HasExtension invalid name = %v", err)
		}
		// Subdirectory inside extDir is skipped cleanly, and Rename failure when manifestPath is a dir rolls back files.
		_ = os.MkdirAll(filepath.Join(extDir, "nested-dir"), 0o755)
		if _, err := store.ListExtensions(ctx, ref); err != nil {
			t.Fatalf("ListExtensions with subdir: %v", err)
		}
		_ = os.MkdirAll(filepath.Join(extDir, "pg_cron.json"), 0o755)
		if err := okStore.InstallExtension(ctx, ref, domain.InstalledExtension{Name: "pg_cron"}, []string{okDeb}); err == nil {
			t.Fatal("expected Rename failure when manifestPath is a directory")
		}
		_ = os.RemoveAll(filepath.Join(extDir, "pg_cron.json"))
		// Unwritable rtDir rejects staging directory creation cleanly.
		_ = os.Chmod(rtDir, 0o555)
		defer func() { _ = os.Chmod(rtDir, 0o755) }()
		if err := okStore.InstallExtension(ctx, ref, domain.InstalledExtension{Name: "pg_cron"}, []string{okDeb}); err == nil {
			t.Fatal("expected Mkdir staging failure on read-only rtDir")
		}
		// Partial commitStagingTree failure (first file succeeds, second collides with non-empty dir) rolls back created files.
		_ = os.Chmod(rtDir, 0o755)
		_ = os.MkdirAll(filepath.Join(rtDir, "usr/share/collide/sub"), 0o755)
		_ = os.WriteFile(filepath.Join(rtDir, "usr/share/collide/sub/keep"), []byte("keep"), 0o644)
		partialDeb := makeDebFile(t, filepath.Join(t.TempDir(), "partial.deb"))
		partialStore := runtimestore.Store{
			Dir: dir,
			Run: fakeExtRunner{unpack: map[string]func(string) error{
				partialDeb: func(staging string) error {
					_ = os.MkdirAll(filepath.Join(staging, "usr/share/rollbackdir"), 0o755)
					_ = os.WriteFile(filepath.Join(staging, "usr/share/rollbackdir/a.txt"), []byte("a"), 0o644)
					_ = os.MkdirAll(filepath.Join(staging, "usr/share"), 0o755)
					return os.WriteFile(filepath.Join(staging, "usr/share/collide"), []byte("c"), 0o644)
				},
			}},
		}
		if err := partialStore.InstallExtension(ctx, ref, domain.InstalledExtension{Name: "pg_cron"}, []string{partialDeb}); err == nil {
			t.Fatal("expected partial commitStagingTree failure")
		}
		if _, err := os.Stat(filepath.Join(rtDir, "usr/share/rollbackdir/a.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected rollback of first file on second file Rename failure, err = %v", err)
		}

		// Overwritten existing base file is restored on partial failure AND protected from RemoveExtension on success.
		baseFile := filepath.Join(rtDir, "usr/share/base-keep.txt")
		_ = os.MkdirAll(filepath.Dir(baseFile), 0o755)
		_ = os.WriteFile(baseFile, []byte("original-base"), 0o644)
		overDeb := makeDebFile(t, filepath.Join(t.TempDir(), "over.deb"))
		overFailStore := runtimestore.Store{
			Dir: dir,
			Run: fakeExtRunner{unpack: map[string]func(string) error{
				overDeb: func(staging string) error {
					_ = os.MkdirAll(filepath.Join(staging, "usr/share"), 0o755)
					_ = os.WriteFile(filepath.Join(staging, "usr/share/base-keep.txt"), []byte("overwritten"), 0o644)
					return os.WriteFile(filepath.Join(staging, "usr/share/collide"), []byte("c"), 0o644)
				},
			}},
		}
		if err := overFailStore.InstallExtension(ctx, ref, domain.InstalledExtension{Name: "pg_cron"}, []string{overDeb}); err == nil {
			t.Fatal("expected collide failure")
		}
		if got, _ := os.ReadFile(baseFile); string(got) != "original-base" {
			t.Fatalf("base-keep.txt was not restored on rollback, got %q", got)
		}
		_ = os.RemoveAll(filepath.Join(rtDir, "usr/share/collide"))
		cleanDeb := makeDebFile(t, filepath.Join(t.TempDir(), "clean-over.deb"))
		cleanOverStore := runtimestore.Store{
			Dir: dir,
			Run: fakeExtRunner{unpack: map[string]func(string) error{
				cleanDeb: func(staging string) error {
					_ = os.MkdirAll(filepath.Join(staging, "usr/share"), 0o755)
					_ = os.WriteFile(filepath.Join(staging, "usr/share/base-keep.txt"), []byte("original-base"), 0o644)
					return os.WriteFile(filepath.Join(staging, "usr/share/ext-only.txt"), []byte("ext"), 0o644)
				},
			}},
		}
		if err := cleanOverStore.InstallExtension(ctx, ref, domain.InstalledExtension{Name: "pg_cron"}, []string{cleanDeb}); err != nil {
			t.Fatalf("cleanOverStore.InstallExtension: %v", err)
		}
		if err := cleanOverStore.RemoveExtension(ctx, ref, "pg_cron"); err != nil {
			t.Fatalf("RemoveExtension: %v", err)
		}
		if _, err := os.Stat(baseFile); err != nil {
			t.Fatalf("pre-existing base file must NOT be removed on RemoveExtension: %v", err)
		}
		_ = os.Remove(baseFile)
	}
}
