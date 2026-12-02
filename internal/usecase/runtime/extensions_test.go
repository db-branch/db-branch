package runtime_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/usecase/runtime"
)

var (
	pg18 = domain.RuntimeRef{Engine: domain.Postgres, Version: "18.7"}
	extA = domain.Artifact{URL: "https://example.test/pgvector.deb", SHA256: "vecsha", Size: 100}
)

type fakeExtCatalog struct {
	fakeCatalog
	exts       map[string][]domain.Artifact
	extVer     map[string]string
	resolveErr error
	availRep   domain.AvailableExtensionReport
	gotPlats   []string
}

func (c *fakeExtCatalog) ResolveExtension(_ context.Context, ref domain.RuntimeRef, extName, platform string) ([]domain.Artifact, string, error) {
	if c.resolveErr != nil {
		return nil, "", c.resolveErr
	}
	key := ref.String() + "/" + extName + "/" + platform
	arts, ok := c.exts[key]
	if !ok {
		return nil, "", domain.ErrExtensionNotFound
	}
	return arts, c.extVer[key], nil
}

func (c *fakeExtCatalog) AvailableExtensions(_ context.Context, _ domain.RuntimeRef, platforms []string) domain.AvailableExtensionReport {
	c.gotPlats = append([]string(nil), platforms...)
	return c.availRep
}

type fakeExtStore struct {
	fakeStore
	exts       map[domain.RuntimeRef]map[string]domain.InstalledExtension
	extListErr error
	hasExtErr  error
	installErr error
	removeErr  error
}

func newFakeExtStore() *fakeExtStore {
	return &fakeExtStore{
		fakeStore: fakeStore{installed: map[domain.RuntimeRef]string{}},
		exts:      map[domain.RuntimeRef]map[string]domain.InstalledExtension{},
	}
}

func (s *fakeExtStore) ListExtensions(_ context.Context, ref domain.RuntimeRef) ([]domain.InstalledExtension, error) {
	if s.extListErr != nil {
		return nil, s.extListErr
	}
	m := s.exts[ref]
	out := make([]domain.InstalledExtension, 0, len(m))
	for _, e := range m {
		out = append(out, e)
	}
	return out, nil
}

func (s *fakeExtStore) HasExtension(_ context.Context, ref domain.RuntimeRef, name string) (bool, error) {
	if s.hasExtErr != nil {
		return false, s.hasExtErr
	}
	_, ok := s.exts[ref][name]
	return ok, nil
}

func (s *fakeExtStore) InstallExtension(_ context.Context, ref domain.RuntimeRef, ext domain.InstalledExtension, archives []string) error {
	if s.installErr != nil {
		return s.installErr
	}
	if s.exts[ref] == nil {
		s.exts[ref] = map[string]domain.InstalledExtension{}
	}
	ext.Files = append([]string(nil), archives...)
	s.exts[ref][ext.Name] = ext
	return nil
}

func (s *fakeExtStore) RemoveExtension(_ context.Context, ref domain.RuntimeRef, name string) error {
	if s.removeErr != nil {
		return s.removeErr
	}
	delete(s.exts[ref], name)
	return nil
}

func newExtService() (runtime.Service, *fakeExtCatalog, *fakeCache, *fakeExtStore) {
	cat := &fakeExtCatalog{
		fakeCatalog: fakeCatalog{arts: map[string]domain.Artifact{}},
		exts: map[string][]domain.Artifact{
			"postgres@18.7/pgvector/amd64/ubuntu-24.04": {extA},
			"postgres@18.7/pg_cron/amd64/ubuntu-24.04":  {{URL: "https://example.test/pg_cron.deb", SHA256: "cronsha", Size: 200}},
		},
		extVer: map[string]string{
			"postgres@18.7/pgvector/amd64/ubuntu-24.04": "0.8.2",
			"postgres@18.7/pg_cron/amd64/ubuntu-24.04":  "1.6.7",
		},
	}
	cache := &fakeCache{}
	store := newFakeExtStore()
	store.installed[pg18] = "/pg18"
	svc := runtime.Service{
		Catalog: cat,
		Cache:   cache,
		Store:   store,
		Arch:    "amd64",
		Distro:  "ubuntu-24.04",
	}
	return svc, cat, cache, store
}

func TestResolveExtension_正規化とエラー処理を行う(t *testing.T) {
	svc, _, _, _ := newExtService()

	arts, ver, err := svc.ResolveExtension(ctx, pg18, "vector", "")
	if err != nil {
		t.Fatalf("ResolveExtension(vector): %v", err)
	}
	if ver != "0.8.2" || !reflect.DeepEqual(arts, []domain.Artifact{extA}) {
		t.Fatalf("got (%v, %q), want ([%v], 0.8.2)", arts, ver, extA)
	}

	if _, _, err := svc.ResolveExtension(ctx, mysql84, "pgvector", ""); !errors.Is(err, domain.ErrExtensionNotFound) {
		t.Fatalf("non-postgres err = %v, want ErrExtensionNotFound", err)
	}
	if _, _, err := svc.ResolveExtension(ctx, pg18, "BAD EXT", ""); !errors.Is(err, domain.ErrInvalidExtension) {
		t.Fatalf("invalid ext err = %v, want ErrInvalidExtension", err)
	}
	if _, _, err := svc.ResolveExtension(ctx, pg18, "unknown_ext", ""); !errors.Is(err, domain.ErrExtensionNotFound) {
		t.Fatalf("unknown ext err = %v, want ErrExtensionNotFound", err)
	}

	svc.Catalog = plainListCatalog{}
	if _, _, err := svc.ResolveExtension(ctx, pg18, "pgvector", ""); !errors.Is(err, domain.ErrExtensionNotFound) {
		t.Fatalf("plain catalog err = %v, want ErrExtensionNotFound", err)
	}
	svc.Catalog = nil
	if _, _, err := svc.ResolveExtension(ctx, pg18, "pgvector", ""); !errors.Is(err, domain.ErrExtensionNotFound) {
		t.Fatalf("nil catalog err = %v, want ErrExtensionNotFound", err)
	}
}

func TestAvailableExtensions_インストール済み状態を付与して返す(t *testing.T) {
	svc, cat, _, store := newExtService()
	cat.availRep = domain.AvailableExtensionReport{
		Items: []domain.AvailableExtension{
			{Name: "pgvector", Compatible: true},
			{Name: "postgis", Compatible: true},
		},
	}
	store.exts[pg18] = map[string]domain.InstalledExtension{
		"pgvector": {Name: "pgvector", Version: "0.8.2"},
	}

	rep := svc.AvailableExtensions(ctx, pg18, nil)
	if !reflect.DeepEqual(cat.gotPlats, []string{"amd64/ubuntu-24.04"}) {
		t.Fatalf("platforms = %v", cat.gotPlats)
	}
	if !rep.Items[0].Installed || rep.Items[1].Installed {
		t.Fatalf("Items = %+v", rep.Items)
	}

	svc.Catalog = nil
	if got := svc.AvailableExtensions(ctx, pg18, nil); len(got.Items) != 0 {
		t.Fatalf("nil catalog = %+v", got)
	}
	svc.Catalog = plainListCatalog{}
	if got := svc.AvailableExtensions(ctx, pg18, nil); len(got.Items) != 0 {
		t.Fatalf("plain catalog = %+v", got)
	}
}

func TestInstallExtension_取得とインストールと再起動通知を行う(t *testing.T) {
	svc, _, cache, store := newExtService()
	svc.RunningInstances = func(_ context.Context, ref domain.RuntimeRef, preloadLibs []string) []string {
		if ref == pg18 && len(preloadLibs) == 1 && preloadLibs[0] == "pg_cron" {
			return []string{"base:app", "branch:feat"}
		}
		return nil
	}

	got, err := svc.InstallExtension(ctx, pg18, "cron")
	if err != nil {
		t.Fatalf("InstallExtension(cron): %v", err)
	}
	if got.Name != "pg_cron" || got.Version != "1.6.7" || !got.RestartRequired || !reflect.DeepEqual(got.AffectedInstances, []string{"base:app", "branch:feat"}) {
		t.Fatalf("got = %+v", got)
	}
	if len(cache.got) != 1 || cache.got[0].SHA256 != "cronsha" {
		t.Fatalf("cache downloads = %+v", cache.got)
	}
	if _, err := svc.InstallExtension(ctx, pg18, "pg_cron"); !errors.Is(err, domain.ErrExtensionInstalled) {
		t.Fatalf("duplicate install err = %v, want ErrExtensionInstalled", err)
	}

	// Uninstalled runtime rejected.
	if _, err := svc.InstallExtension(ctx, domain.RuntimeRef{Engine: domain.Postgres, Version: "17.12"}, "pgvector"); !errors.Is(err, domain.ErrRuntimeNotInstalled) {
		t.Fatalf("missing runtime err = %v, want ErrRuntimeNotInstalled", err)
	}

	// Download failure skips Store.InstallExtension.
	cache.err = errors.New("net boom")
	if _, err := svc.InstallExtension(ctx, pg18, "pgvector"); err == nil || !strings.Contains(err.Error(), "net boom") {
		t.Fatalf("cache err = %v", err)
	}
	if has, _ := store.HasExtension(ctx, pg18, "pgvector"); has {
		t.Fatal("pgvector should not be installed after download failure")
	}

	// Plain store (without ExtensionStore) fails cleanly.
	svc.Store = &fakeStore{installed: map[domain.RuntimeRef]string{pg18: "/pg18"}}
	if _, err := svc.InstallExtension(ctx, pg18, "pgvector"); err == nil {
		t.Fatal("expected error for store without ExtensionStore")
	}
}

func TestInstallExtensionFromArtifacts_ピアアーティファクトから展開する(t *testing.T) {
	svc, _, _, store := newExtService()
	got, err := svc.InstallExtensionFromArtifacts(ctx, pg18, "pgvector", "0.8.2", []domain.Artifact{extA})
	if err != nil {
		t.Fatalf("InstallExtensionFromArtifacts: %v", err)
	}
	if got.Name != "pgvector" || got.Version != "0.8.2" || got.RestartRequired {
		t.Fatalf("got = %+v", got)
	}
	if has, _ := store.HasExtension(ctx, pg18, "pgvector"); !has {
		t.Fatal("expected pgvector in store")
	}

	path, err := svc.ExtensionArtifactPath(ctx, pg18, "pgvector", "", 0)
	if err != nil || path != "/cache/vecsha" {
		t.Fatalf("ExtensionArtifactPath = (%q, %v)", path, err)
	}
	if _, err := svc.ExtensionArtifactPath(ctx, pg18, "pgvector", "", 1); err == nil {
		t.Fatal("expected out of range error")
	}
}

func TestListAndRemoveExtension_使用中ガードと削除を行う(t *testing.T) {
	svc, _, _, store := newExtService()
	if _, err := svc.InstallExtension(ctx, pg18, "pgvector"); err != nil {
		t.Fatal(err)
	}
	list, err := svc.ListExtensions(ctx, pg18)
	if err != nil || len(list) != 1 || list[0].Name != "pgvector" {
		t.Fatalf("ListExtensions = (%+v, %v)", list, err)
	}

	svc.ExtInUse = func(_ context.Context, ref domain.RuntimeRef, spec domain.PGExtensionSpec) (bool, error) {
		return ref == pg18 && spec.Name == "pgvector", nil
	}
	if err := svc.RemoveExtension(ctx, pg18, "vector"); !errors.Is(err, domain.ErrInUse) {
		t.Fatalf("RemoveExtension while in use = %v, want ErrInUse", err)
	}

	svc.ExtInUse = func(context.Context, domain.RuntimeRef, domain.PGExtensionSpec) (bool, error) {
		return false, errors.New("probe err")
	}
	if err := svc.RemoveExtension(ctx, pg18, "pgvector"); err == nil || !strings.Contains(err.Error(), "probe err") {
		t.Fatalf("ExtInUse error = %v", err)
	}

	svc.ExtInUse = func(context.Context, domain.RuntimeRef, domain.PGExtensionSpec) (bool, error) {
		return false, nil
	}
	if err := svc.RemoveExtension(ctx, pg18, "pgvector"); err != nil {
		t.Fatalf("RemoveExtension: %v", err)
	}
	if err := svc.RemoveExtension(ctx, pg18, "pgvector"); !errors.Is(err, domain.ErrExtensionNotInstalled) {
		t.Fatalf("RemoveExtension missing = %v, want ErrExtensionNotInstalled", err)
	}

	store.extListErr = errors.New("list boom")
	if _, err := svc.ListExtensions(ctx, pg18); err == nil {
		t.Fatal("expected list error")
	}
	if _, err := svc.ListExtensions(ctx, domain.RuntimeRef{Engine: domain.Postgres, Version: "17.0"}); !errors.Is(err, domain.ErrRuntimeNotInstalled) {
		t.Fatalf("uninstalled list err = %v, want ErrRuntimeNotInstalled", err)
	}

	// Store error branches across List/Install/Remove/ArtifactPath.
	svcPlain := svc
	svcPlain.Store = &fakeStore{installed: map[domain.RuntimeRef]string{pg18: "/pg18"}}
	if got, err := svcPlain.ListExtensions(ctx, pg18); err != nil || len(got) != 0 {
		t.Fatalf("plain store ListExtensions = (%v, %v)", got, err)
	}
	if err := svcPlain.RemoveExtension(ctx, pg18, "pgvector"); err == nil {
		t.Fatal("expected plain store remove error")
	}
	if err := svc.RemoveExtension(ctx, mysql84, "pgvector"); !errors.Is(err, domain.ErrExtensionNotFound) {
		t.Fatalf("non-postgres remove err = %v", err)
	}

	store.hasExtErr = errors.New("has ext boom")
	if _, err := svc.InstallExtensionFromArtifacts(ctx, pg18, "pgvector", "0.8.2", []domain.Artifact{extA}); err == nil {
		t.Fatal("expected hasExtErr")
	}
	if err := svc.RemoveExtension(ctx, pg18, "pgvector"); err == nil {
		t.Fatal("expected remove hasExtErr")
	}
	store.hasExtErr = nil

	store.installErr = errors.New("install boom")
	if _, err := svc.InstallExtension(ctx, pg18, "pgvector"); err == nil {
		t.Fatal("expected installErr")
	}
	store.installErr = nil

	store.err = errors.New("store down")
	if _, err := svc.ListExtensions(ctx, pg18); err == nil {
		t.Fatal("expected store.Has err on ListExtensions")
	}
	if _, err := svc.InstallExtension(ctx, pg18, "pgvector"); err == nil {
		t.Fatal("expected store.Has err on InstallExtension")
	}
	store.err = nil

	if _, err := svc.ExtensionArtifactPath(ctx, pg18, "unknown", "", 0); !errors.Is(err, domain.ErrExtensionNotFound) {
		t.Fatalf("artifact path unknown err = %v", err)
	}

	// ExtensionInUse: nil hook -> false; true/false -> mirrored; missing ext -> false; bad args -> err.
	if _, err := svc.InstallExtension(ctx, pg18, "pgvector"); err != nil {
		t.Fatal(err)
	}
	if used, err := svc.ExtensionInUse(ctx, pg18, "pgvector"); err != nil || used {
		t.Fatalf("nil ExtInUse = (%v, %v)", used, err)
	}
	svc.ExtInUse = func(context.Context, domain.RuntimeRef, domain.PGExtensionSpec) (bool, error) { return true, nil }
	if used, err := svc.ExtensionInUse(ctx, pg18, "vector"); err != nil || !used {
		t.Fatalf("true ExtInUse = (%v, %v)", used, err)
	}
	if used, err := svc.ExtensionInUse(ctx, pg18, "postgis"); err != nil || used {
		t.Fatalf("uninstalled ExtensionInUse = (%v, %v)", used, err)
	}
	if _, err := svc.ExtensionInUse(ctx, mysql84, "pgvector"); !errors.Is(err, domain.ErrExtensionNotFound) {
		t.Fatalf("non-postgres ExtensionInUse err = %v", err)
	}
	if _, err := svc.ExtensionInUse(ctx, domain.RuntimeRef{Engine: domain.Postgres, Version: "17.0"}, "pgvector"); !errors.Is(err, domain.ErrRuntimeNotInstalled) {
		t.Fatalf("missing runtime ExtensionInUse err = %v", err)
	}
}
