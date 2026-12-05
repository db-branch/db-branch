package module_test

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/filestore"
	"github.com/db-branch/db-branch/internal/usecase/module"
)

var ctx = context.Background()

type fakeApt struct {
	installed  map[string]string
	candidates map[string]string
	ran        []string
	failOn     string
}

func (f *fakeApt) fail(op string) error {
	if f.failOn == op {
		return errors.New(op + " failed")
	}
	return nil
}

func (f *fakeApt) Installed(_ context.Context, prefix string) (map[string]string, error) {
	out := map[string]string{}
	for p, v := range f.installed {
		if strings.HasPrefix(p, prefix) {
			out[p] = v
		}
	}
	return out, f.fail("installed")
}
func (f *fakeApt) Candidate(_ context.Context, pkg string) (string, error) {
	return f.candidates[pkg], f.fail("candidate")
}
func (f *fakeApt) Search(_ context.Context, prefix string) (map[string]string, error) {
	return map[string]string{
		"db-branch-proxysql":        "ProxySQL routing",
		"db-branch-Bad":             "x",
		"db-branch-audit":           "Audit trail",
		"db-branch-auth":            "Authentication",
		"db-branch-history":         "Branch history",
		"db-branch-anon":            "Anonymize",
		"db-branch-diff":            "Branch diff",
		"db-branch-fsx":             "FSx storage",
		"db-branch-greenmask":       "Greenmask",
		"db-branch-greenmask-mysql": "Greenmask MySQL",
		"db-branch-masking":         "Masking",
	}, f.fail("search")
}
func (f *fakeApt) Install(_ context.Context, pkg, v string) error {
	f.ran = append(f.ran, "install "+pkg+"="+v)
	if err := f.fail("install"); err != nil {
		return err
	}
	f.installed[pkg] = v
	return nil
}
func (f *fakeApt) Remove(_ context.Context, pkg string) error {
	f.ran = append(f.ran, "remove "+pkg)
	delete(f.installed, pkg)
	return f.fail("remove")
}

func newService(t *testing.T) (*module.Service, *fakeApt) {
	apt := &fakeApt{installed: map[string]string{"db-branch": "1.0"}, candidates: map[string]string{"db-branch-proxysql": "1.0"}}
	st := &filestore.Store{Path: filepath.Join(t.TempDir(), "state.json")}
	return &module.Service{Store: st, Packages: apt}, apt
}

func TestInstall_いま入れられる版を記録し各ノードがその版に揃える(t *testing.T) {
	s, apt := newService(t)
	m, err := s.Install(ctx, "proxysql", "")
	if err != nil || m.Version != "1.0" || !m.Wanted {
		t.Fatalf("Install = %+v %v", m, err)
	}
	changed, err := s.Sync(ctx)
	if err != nil || !changed || strings.Join(apt.ran, ",") != "install db-branch-proxysql=1.0" {
		t.Errorf("sync: %v %v %v", changed, err, apt.ran)
	}
	if changed, _ := s.Sync(ctx); changed {
		t.Error("in line already: nothing to do")
	}
	// Another node's version differs: it is brought to the recorded one.
	apt.installed["db-branch-proxysql"] = "0.9"
	apt.ran = nil
	_, _ = s.Sync(ctx)
	if strings.Join(apt.ran, ",") != "install db-branch-proxysql=1.0" {
		t.Errorf("ran %v", apt.ran)
	}
}

func TestInstall_版を指定でき存在しない名前やパッケージは断る(t *testing.T) {
	s, _ := newService(t)
	if m, err := s.Install(ctx, "auth", "2.1"); err != nil || m.Version != "2.1" {
		t.Errorf("explicit version: %+v %v", m, err)
	}
	if _, err := s.Install(ctx, "Bad Name", ""); !errors.Is(err, domain.ErrInvalidModule) {
		t.Errorf("bad name: %v", err)
	}
	if _, err := s.Install(ctx, "nope", ""); !errors.Is(err, module.ErrUnavailable) {
		t.Errorf("no package: %v", err)
	}
	s2, apt := newService(t)
	apt.failOn = "candidate"
	if _, err := s2.Install(ctx, "proxysql", ""); err == nil {
		t.Error("apt failure: want error")
	}
}

func TestRemove_全ノードから消す(t *testing.T) {
	s, apt := newService(t)
	_, _ = s.Install(ctx, "proxysql", "")
	_, _ = s.Sync(ctx)
	if err := s.Remove(ctx, "proxysql"); err != nil {
		t.Fatal(err)
	}
	apt.ran = nil
	if changed, err := s.Sync(ctx); !changed || err != nil || strings.Join(apt.ran, ",") != "remove db-branch-proxysql" {
		t.Errorf("sync: %v %v %v", changed, err, apt.ran)
	}
	list, _ := s.List(ctx)
	if len(list) != 1 || list[0].Wanted {
		t.Errorf("list = %+v", list)
	}
	if err := s.Remove(ctx, "proxysql"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("removed twice: %v", err)
	}
}

func TestAdopt_手で入れたモジュールをクラスタのものにする(t *testing.T) {
	s, apt := newService(t)
	apt.installed["db-branch-proxysql"] = "0.9"
	apt.installed["db-branch-Weird"] = "1"
	if err := s.Adopt(ctx); err != nil {
		t.Fatal(err)
	}
	list, _ := s.List(ctx)
	if len(list) != 1 || list[0].Name != "proxysql" || list[0].Version != "0.9" || !list[0].Wanted {
		t.Errorf("list = %+v", list)
	}
	// A decision already recorded (here: removed) wins over what is installed.
	_ = s.Remove(ctx, "proxysql")
	_ = s.Adopt(ctx)
	if list, _ := s.List(ctx); list[0].Wanted {
		t.Error("adopt must not undo a removal")
	}
}

func TestAdoptとSync_提供終了のモジュールは記録せず入れにも行かない(t *testing.T) {
	s, apt := newService(t)
	apt.installed["db-branch-masking"] = "0.2.0"
	if err := s.Adopt(ctx); err != nil {
		t.Fatal(err)
	}
	if list, _ := s.List(ctx); len(list) != 0 {
		t.Fatalf("a discontinued package installed by hand was recorded: %+v", list)
	}
	// A module recorded before the discontinuation is never installed on a node that lacks it.
	if err := s.Store.PutModule(ctx, domain.ModuleSpec{Name: "diff", Version: "0.2.0", Wanted: true}); err != nil {
		t.Fatal(err)
	}
	res, err := s.SyncReport(ctx)
	if err != nil || res.Changed || len(res.Failed) != 0 || len(apt.ran) != 0 {
		t.Errorf("sync = %+v %v ran %v", res, err, apt.ran)
	}
	// Removing it still removes the package.
	apt.installed["db-branch-diff"] = "0.2.0"
	if err := s.Remove(ctx, "diff"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Sync(ctx); err != nil || strings.Join(apt.ran, ",") != "remove db-branch-diff" {
		t.Errorf("ran %v %v", apt.ran, err)
	}
}

func Test失敗はそのまま返す(t *testing.T) {
	for _, op := range []string{"installed", "install", "remove"} {
		s, apt := newService(t)
		_, _ = s.Install(ctx, "proxysql", "")
		if op == "remove" {
			apt.installed["db-branch-proxysql"] = "1.0"
			_ = s.Remove(ctx, "proxysql")
		}
		apt.failOn = op
		if _, err := s.Sync(ctx); err == nil {
			t.Errorf("sync with %s failing: want error", op)
		}
	}
	s, apt := newService(t)
	apt.failOn = "installed"
	if err := s.Adopt(ctx); err == nil {
		t.Error("adopt: want error")
	}
}

type brokenStore struct{ domain.ModuleStore }

func (brokenStore) ListModules(context.Context) ([]domain.ModuleSpec, error) {
	return nil, errors.New("raft down")
}

func Test記録を読めなければエラー(t *testing.T) {
	s := &module.Service{Store: brokenStore{}, Packages: &fakeApt{installed: map[string]string{}}}
	if _, err := s.Sync(ctx); err == nil {
		t.Error("sync")
	}
	if err := s.Remove(ctx, "x"); err == nil {
		t.Error("remove")
	}
	if err := s.Adopt(ctx); err == nil {
		t.Error("adopt")
	}
}

func TestAvailable_リポジトリにあるモジュールを説明つきで返す(t *testing.T) {
	s, apt := newService(t)
	got, err := s.Available(ctx)
	if err != nil || len(got) != 10 || got["audit"] != "Audit trail" || got["diff"] != "Branch diff" {
		t.Errorf("Available = %v %v", got, err)
	}
	apt.failOn = "search"
	if _, err := s.Available(ctx); err == nil {
		t.Error("want error")
	}
}

func TestListedAvailable_既定_設定変更_ワイルドカードで絞り込み一覧外も名前指定InstallとListできる(t *testing.T) {
	s, apt := newService(t)
	apt.candidates["db-branch-history"] = "0.2.0"

	// Default: only audit, auth, history, proxysql.
	got, err := s.ListedAvailable(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 || got["audit"] == "" || got["auth"] == "" || got["history"] == "" || got["proxysql"] == "" {
		t.Errorf("default ListedAvailable = %v", got)
	}
	for _, hidden := range []string{"anon", "diff", "fsx", "greenmask", "greenmask-mysql", "masking"} {
		if _, ok := got[hidden]; ok {
			t.Errorf("hidden module %q appeared in default ListedAvailable", hidden)
		}
	}

	// Custom modules.listed setting expands or changes the list (fsx is offered; diff is discontinued).
	listed := "audit, fsx, diff"
	s.Listed = func(context.Context) string { return listed }
	got, err = s.ListedAvailable(ctx)
	if err != nil || len(got) != 2 || got["audit"] == "" || got["fsx"] == "" || got["diff"] != "" {
		t.Errorf("custom ListedAvailable = %v %v", got, err)
	}

	// "*" shows every valid module APT offers, except the discontinued ones.
	listed = "*"
	got, err = s.ListedAvailable(ctx)
	if err != nil || len(got) != 5 || got["masking"] != "" || got["fsx"] == "" {
		t.Errorf("wildcard ListedAvailable = %v %v", got, err)
	}

	// Search error propagates.
	apt.failOn = "search"
	if _, err := s.ListedAvailable(ctx); err == nil {
		t.Error("want error when search fails")
	}
	apt.failOn = ""

	// Even when hidden from ListedAvailable, Install and List keep working for any module.
	listed = "audit,auth,history,proxysql"
	if m, err := s.Install(ctx, "history", ""); err != nil || !m.Wanted || m.Name != "history" {
		t.Fatalf("Install unlisted module = %+v %v", m, err)
	}
	list, err := s.List(ctx)
	if err != nil || len(list) != 1 || list[0].Name != "history" {
		t.Errorf("List after installing unlisted module = %+v %v", list, err)
	}
}

func TestSync_ロールアウトで入れた版は記録が古くても戻さない(t *testing.T) {
	s, apt := newService(t)
	_, _ = s.Install(ctx, "proxysql", "1.0")
	_, _ = s.Sync(ctx)
	// A rollout moved this node to 1.1; the record catches up when it ends.
	apt.installed["db-branch-proxysql"] = "1.1"
	s.Rolled = func(context.Context) map[string]string { return map[string]string{"db-branch-proxysql": "1.1"} }
	apt.ran = nil
	if changed, err := s.Sync(ctx); changed || err != nil || len(apt.ran) != 0 {
		t.Errorf("sync: %v %v %v", changed, err, apt.ran)
	}
	// Another version still converges to the record.
	apt.installed["db-branch-proxysql"] = "0.9"
	_, _ = s.Sync(ctx)
	if strings.Join(apt.ran, ",") != "install db-branch-proxysql=1.0" {
		t.Errorf("ran %v", apt.ran)
	}
}

func TestInstallRuntime_エンジン用のランタイムモジュールを記録する(t *testing.T) {
	s, apt := newService(t)
	apt.candidates["db-branch-rt-clickhouse"] = "0.3.0"

	m, err := s.InstallRuntime(ctx, "clickhouse", "", "")
	want := domain.ModuleSpec{Name: "rt-clickhouse", Version: "0.3.0", Wanted: true, Kind: domain.ModuleKindRuntime, Source: domain.SourceAPT}
	if err != nil || !reflect.DeepEqual(m, want) {
		t.Fatalf("InstallRuntime = %+v, %v; want %+v", m, err, want)
	}
	changed, err := s.Sync(ctx)
	if err != nil || !changed || strings.Join(apt.ran, ",") != "install db-branch-rt-clickhouse=0.3.0" {
		t.Errorf("sync: %v %v %v", changed, err, apt.ran)
	}
}

func TestInstallRuntime_APT以外の配布は版が必須でAPTの同期の対象にしない(t *testing.T) {
	s, apt := newService(t)
	if _, err := s.InstallRuntime(ctx, "duckdb", "", domain.SourceLocal); err == nil {
		t.Error("a local runtime module without a version was accepted")
	}
	m, err := s.InstallRuntime(ctx, "duckdb", "0.1.0", domain.SourceLocal)
	if err != nil || m.Source != domain.SourceLocal || m.Version != "0.1.0" {
		t.Fatalf("InstallRuntime = %+v, %v", m, err)
	}
	if changed, err := s.Sync(ctx); err != nil || changed || len(apt.ran) != 0 {
		t.Errorf("APT was used for a local module: %v %v %v", changed, err, apt.ran)
	}
	if _, err := s.InstallRuntime(ctx, "duckdb", "0.1.0", "carrier-pigeon"); err == nil {
		t.Error("an unknown source was accepted")
	}
}

func TestInstallRuntime_不正なエンジン名やパッケージなしは断る(t *testing.T) {
	s, _ := newService(t)
	for _, e := range []string{"mysql", "postgres", "Bad Name", ""} {
		if _, err := s.InstallRuntime(ctx, e, "1.0", ""); !errors.Is(err, domain.ErrInvalidModule) {
			t.Errorf("InstallRuntime(%q) = %v, want ErrInvalidModule", e, err)
		}
	}
	if _, err := s.InstallRuntime(ctx, "nopackage", "", ""); !errors.Is(err, module.ErrUnavailable) {
		t.Errorf("no package: %v", err)
	}
}

func TestInstallRuntime_全ノードがプロトコル21になるまで記録しない(t *testing.T) {
	s, apt := newService(t)
	apt.candidates["db-branch-rt-clickhouse"] = "0.3.0"
	nodes := []domain.Node{{Name: "a", Protocol: 21}, {Name: "b", Protocol: 18}}
	s.Nodes = func(context.Context) ([]domain.Node, error) { return nodes, nil }

	if _, err := s.InstallRuntime(ctx, "clickhouse", "", ""); !errors.Is(err, domain.ErrClusterUpgrading) {
		t.Fatalf("with a node at protocol 18: %v, want ErrClusterUpgrading", err)
	}
	if list, _ := s.List(ctx); len(list) != 0 {
		t.Errorf("recorded anyway: %+v", list)
	}
	nodes[1].Protocol = 21
	if _, err := s.InstallRuntime(ctx, "clickhouse", "", ""); err != nil {
		t.Errorf("every node at 21: %v", err)
	}
	s.Nodes = func(context.Context) ([]domain.Node, error) { return nil, errors.New("down") }
	if _, err := s.InstallRuntime(ctx, "clickhouse", "", ""); err == nil {
		t.Error("an unreadable node list was taken as permission")
	}
	// plain modules never wait for it
	s.Nodes = func(context.Context) ([]domain.Node, error) { return []domain.Node{{Name: "old", Protocol: 18}}, nil }
	if _, err := s.Install(ctx, "proxysql", ""); err != nil {
		t.Errorf("Install of a plain module = %v", err)
	}
}

func TestランタイムモジュールのパッケージはAdoptされずAvailableにも出ない(t *testing.T) {
	s, apt := newService(t)
	apt.installed["db-branch-rt-clickhouse"] = "0.3.0"
	apt.installed["db-branch-auth"] = "1.0"
	if err := s.Adopt(ctx); err != nil {
		t.Fatal(err)
	}
	list, _ := s.List(ctx)
	if len(list) != 1 || list[0].Name != "auth" {
		t.Errorf("adopted = %+v, want only the plain module", list)
	}
}

func TestRemove_ランタイムモジュールも名前で消せる(t *testing.T) {
	s, apt := newService(t)
	apt.candidates["db-branch-rt-clickhouse"] = "0.3.0"
	_, _ = s.InstallRuntime(ctx, "clickhouse", "", "")
	_, _ = s.Sync(ctx)
	apt.ran = nil
	if err := s.Remove(ctx, "rt-clickhouse"); err != nil {
		t.Fatal(err)
	}
	if changed, err := s.Sync(ctx); err != nil || !changed || strings.Join(apt.ran, ",") != "remove db-branch-rt-clickhouse" {
		t.Errorf("sync after remove: %v %v %v", changed, err, apt.ran)
	}
}

func TestForget_削除済みの記録だけを消し_有効や未記録やパッケージ残存は拒否する(t *testing.T) {
	s, _ := newService(t)
	if err := s.Forget(ctx, "proxysql"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing: %v, want ErrNotFound", err)
	}
	_, _ = s.Install(ctx, "proxysql", "")
	_, _ = s.Sync(ctx)
	if err := s.Forget(ctx, "proxysql"); !errors.Is(err, domain.ErrConflict) || !strings.Contains(err.Error(), "remove") {
		t.Fatalf("wanted: %v, want ErrConflict mentioning remove", err)
	}
	if err := s.Remove(ctx, "proxysql"); err != nil {
		t.Fatal(err)
	}
	// Package is still installed on this node before Sync finishes.
	if err := s.Forget(ctx, "proxysql"); !errors.Is(err, domain.ErrConflict) || !strings.Contains(err.Error(), "another node") {
		t.Fatalf("still installed on this node: %v, want ErrConflict warning about other nodes", err)
	}
	if list, _ := s.List(ctx); len(list) != 1 {
		t.Fatalf("record was deleted while package remained: %+v", list)
	}
	// Once uninstalled on this node, Forget removes the cluster record.
	if _, err := s.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Forget(ctx, "proxysql"); err != nil {
		t.Fatalf("forget removed: %v", err)
	}
	if list, _ := s.List(ctx); len(list) != 0 {
		t.Errorf("still listed after forget: %+v", list)
	}
	if err := s.Forget(ctx, "proxysql"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("forget twice: %v, want ErrNotFound", err)
	}
}

func TestForget_全ノードがプロトコル22になるまで記録を消さない(t *testing.T) {
	s, _ := newService(t)
	_, _ = s.Install(ctx, "proxysql", "1.0")
	_ = s.Remove(ctx, "proxysql")

	nodes := []domain.Node{{Name: "a", Protocol: 22}, {Name: "b", Protocol: 21}}
	s.Nodes = func(context.Context) ([]domain.Node, error) { return nodes, nil }
	if err := s.Forget(ctx, "proxysql"); !errors.Is(err, domain.ErrClusterUpgrading) {
		t.Fatalf("with a node at protocol 21: %v, want ErrClusterUpgrading", err)
	}
	if list, _ := s.List(ctx); len(list) != 1 {
		t.Fatalf("deleted while upgrading: %+v", list)
	}

	nodes[1].Protocol = 22
	if err := s.Forget(ctx, "proxysql"); err != nil {
		t.Fatalf("every node at 22: %v", err)
	}
	if list, _ := s.List(ctx); len(list) != 0 {
		t.Errorf("list after forget = %+v", list)
	}

	s.Nodes = func(context.Context) ([]domain.Node, error) { return nil, errors.New("down") }
	if err := s.Forget(ctx, "proxysql"); err == nil {
		t.Error("unreadable node list must fail")
	}
}

func TestForget_ストアやパッケージ取得の失敗をそのまま返す(t *testing.T) {
	s := &module.Service{Store: brokenStore{}, Packages: &fakeApt{installed: map[string]string{}}}
	if err := s.Forget(ctx, "x"); err == nil {
		t.Error("broken store: want error")
	}
	s2, apt := newService(t)
	_, _ = s2.Install(ctx, "proxysql", "1.0")
	_ = s2.Remove(ctx, "proxysql")
	apt.failOn = "installed"
	if err := s2.Forget(ctx, "proxysql"); err == nil {
		t.Error("installed failure: want error")
	}
}

func TestSync_ロールアウト中はaptに触れない(t *testing.T) {
	s, apt := newService(t)
	_, _ = s.Install(ctx, "proxysql", "1.0")
	apt.ran = nil
	s.Busy = func(context.Context) bool { return true }
	if res, err := s.SyncReport(ctx); !res.Skipped || res.Changed || err != nil || len(apt.ran) != 0 {
		t.Errorf("sync during a rollout: %+v %v %v", res, err, apt.ran)
	}
	s.Busy = func(context.Context) bool { return false }
	if _, err := s.Sync(ctx); err != nil || len(apt.ran) != 1 {
		t.Errorf("sync after it: %v %v", err, apt.ran)
	}
}

func TestSyncReport_導入済みがクラスタ記録より新しければダウングレードせずAheadとして返す(t *testing.T) {
	s, apt := newService(t)
	_, _ = s.Install(ctx, "proxysql", "0.0.0~dev20261122011940.854bd9e")
	apt.installed["db-branch-proxysql"] = "0.3.0"
	apt.ran = nil

	res, err := s.SyncReport(ctx)
	if err != nil {
		t.Fatalf("SyncReport error = %v, want nil", err)
	}
	if res.Changed || len(apt.ran) != 0 {
		t.Fatalf("must not downgrade or run apt: changed=%v ran=%v", res.Changed, apt.ran)
	}
	if len(res.Ahead) != 1 {
		t.Fatalf("Ahead = %+v, want 1 item", res.Ahead)
	}
	got := res.Ahead[0]
	if got.Name != "proxysql" || got.Package != "db-branch-proxysql" || got.Installed != "0.3.0" || got.Recorded != "0.0.0~dev20261122011940.854bd9e" {
		t.Errorf("Ahead[0] = %+v", got)
	}

	// Once the cluster record catches up, Ahead clears and no apt runs.
	_, _ = s.Install(ctx, "proxysql", "0.3.0")
	res, err = s.SyncReport(ctx)
	if err != nil || res.Changed || len(res.Ahead) != 0 || len(apt.ran) != 0 {
		t.Errorf("after cluster aligned: res=%+v err=%v ran=%v", res, err, apt.ran)
	}
}

func TestSyncReport_ロールアウトによる先行版はAheadとして報告しない(t *testing.T) {
	s, apt := newService(t)
	_, _ = s.Install(ctx, "proxysql", "0.2.7")
	apt.installed["db-branch-proxysql"] = "0.3.0"
	s.Rolled = func(context.Context) map[string]string { return map[string]string{"db-branch-proxysql": "0.3.0"} }

	res, err := s.SyncReport(ctx)
	if err != nil || res.Changed || len(res.Ahead) != 0 || len(apt.ran) != 0 {
		t.Errorf("rolled ahead: res=%+v err=%v ran=%v", res, err, apt.ran)
	}
}

func TestSyncReport_失敗したモジュールをFailedに記録し他モジュールは継続する(t *testing.T) {
	s, apt := newService(t)
	apt.candidates["db-branch-audit"] = "1.0"
	_, _ = s.Install(ctx, "proxysql", "1.0")
	_, _ = s.Install(ctx, "audit", "")
	apt.installed["db-branch-audit"] = "1.0"
	_ = s.Remove(ctx, "audit")
	apt.failOn = "install"

	res, err := s.SyncReport(ctx)
	if err == nil {
		t.Fatal("want error when install fails")
	}
	if !res.Changed {
		t.Error("audit removal succeeded, so Changed should be true")
	}
	if len(res.Failed) != 1 || res.Failed[0].Name != "proxysql" || res.Failed[0].Op != "install" || res.Failed[0].Err == nil {
		t.Errorf("Failed = %+v", res.Failed)
	}
}

type fakeRuntimeSync struct {
	installed map[string]string
	getErr    error
	installFn func(ctx context.Context, m domain.ModuleSpec, archivePath string, upgrade bool) error
	removeErr error
	ran       []string
}

func (f *fakeRuntimeSync) InstalledVersion(engine string) (string, bool, error) {
	if f.getErr != nil {
		return "", false, f.getErr
	}
	v, ok := f.installed[engine]
	return v, ok, nil
}

func (f *fakeRuntimeSync) InstallFromArchive(ctx context.Context, m domain.ModuleSpec, archivePath string, upgrade bool) error {
	f.ran = append(f.ran, "install "+m.Engine()+"="+m.Version+" from "+archivePath)
	if f.installFn != nil {
		if err := f.installFn(ctx, m, archivePath, upgrade); err != nil {
			return err
		}
	}
	if f.installed == nil {
		f.installed = map[string]string{}
	}
	f.installed[m.Engine()] = m.Version
	return nil
}

func (f *fakeRuntimeSync) Remove(_ context.Context, engine string) error {
	f.ran = append(f.ran, "remove "+engine)
	if f.removeErr != nil {
		return f.removeErr
	}
	delete(f.installed, engine)
	return nil
}

type fakeArtifactCache struct {
	paths map[string]string
	err   error
	got   []domain.Artifact
}

func (f *fakeArtifactCache) Get(_ context.Context, a domain.Artifact) (string, error) {
	f.got = append(f.got, a)
	if f.err != nil {
		return "", f.err
	}
	if p, ok := f.paths[a.SHA256]; ok {
		return p, nil
	}
	return "/cache/" + a.SHA256, nil
}

type fakeUsage struct {
	bases    []string
	branches []string
	err      error
}

func (f *fakeUsage) InUse(_ context.Context, _ domain.Engine) ([]string, []string, error) {
	return f.bases, f.branches, f.err
}

func sampleGitHubModule(ver string) domain.ModuleSpec {
	validFP := "sha256:66687aadf862bd776c8fc18b8e9f8e20089714856ee233b3902a591d0d5f2925" // sha256(32 zero bytes)
	validSHA := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	return domain.ModuleSpec{
		Name:           "rt-clickhouse",
		Version:        ver,
		Wanted:         true,
		Kind:           domain.ModuleKindRuntime,
		Source:         domain.SourceGitHub,
		Repo:           "github.com/db-branch/db-branch-rt-clickhouse",
		Tag:            "v" + ver,
		KeyID:          "dbbranch-2026",
		KeyFingerprint: validFP,
		PublicKey:      "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
		Assets: map[string]domain.ModuleAssetSpec{
			"amd64": {Name: "rt.tar.gz", URL: "https://example.com/rt-" + ver + ".tar.gz", SHA256: validSHA, Size: 100},
		},
	}
}

func TestInstallRuntimeGitHub_045混在中は拒否し全ノード34以上で記録してSyncとRemoveとForgetが動く(t *testing.T) {
	s, apt := newService(t)
	rtSync := &fakeRuntimeSync{installed: map[string]string{}}
	cache := &fakeArtifactCache{}
	usage := &fakeUsage{}
	s.RuntimeSync = rtSync
	s.Artifacts = cache
	s.Arch = "amd64"
	s.Usage = usage

	nodes := []domain.Node{
		{Name: "n1", Protocol: domain.ProtocolRuntimeModuleCluster},
		{Name: "n2", Protocol: domain.ProtocolRuntimeArtifacts}, // 0.4.5 = 33
	}
	s.Nodes = func(context.Context) ([]domain.Node, error) { return nodes, nil }

	m010 := sampleGitHubModule("0.1.0")
	if _, err := s.InstallRuntimeGitHub(ctx, m010, false); !errors.Is(err, domain.ErrClusterUpgrading) || !strings.Contains(err.Error(), "33") {
		t.Fatalf("with 0.4.5 node: %v, want ErrClusterUpgrading mentioning protocol", err)
	}
	// Protocol 34 (PG-EXT) is still below ProtocolRuntimeModuleCluster (35).
	nodes[1].Protocol = domain.ProtocolRuntimeExtensions
	if _, err := s.InstallRuntimeGitHub(ctx, m010, false); !errors.Is(err, domain.ErrClusterUpgrading) || !strings.Contains(err.Error(), "34") {
		t.Fatalf("with protocol 34 node: %v, want ErrClusterUpgrading mentioning protocol 34", err)
	}

	nodes[1].Protocol = domain.ProtocolRuntimeModuleCluster
	got, err := s.InstallRuntimeGitHub(ctx, m010, false)
	if err != nil || !got.Wanted || got.Source != domain.SourceGitHub || got.Version != "0.1.0" {
		t.Fatalf("InstallRuntimeGitHub = %+v, %v", got, err)
	}
	// Duplicate non-upgrade is refused.
	if _, err := s.InstallRuntimeGitHub(ctx, m010, false); !errors.Is(err, domain.ErrAlreadyInstalled) {
		t.Fatalf("duplicate install = %v, want ErrAlreadyInstalled", err)
	}

	// Sync installs via ArtifactCache without touching APT.
	res, err := s.SyncReport(ctx)
	if err != nil || !res.Changed || !res.RuntimeChanged || len(apt.ran) != 0 {
		t.Fatalf("sync install: res=%+v err=%v apt=%v", res, err, apt.ran)
	}
	if len(cache.got) != 1 || cache.got[0].SHA256 != m010.Assets["amd64"].SHA256 || rtSync.installed["clickhouse"] != "0.1.0" {
		t.Fatalf("cache=%+v installed=%+v", cache.got, rtSync.installed)
	}
	// Second sync is a no-op.
	res, err = s.SyncReport(ctx)
	if err != nil || res.Changed || res.RuntimeChanged {
		t.Fatalf("second sync = %+v, %v", res, err)
	}

	// Upgrade to 0.2.0 and sync.
	m020 := sampleGitHubModule("0.2.0")
	if _, err := s.InstallRuntimeGitHub(ctx, m020, true); err != nil {
		t.Fatalf("upgrade record = %v", err)
	}
	res, err = s.SyncReport(ctx)
	if err != nil || !res.Changed || !res.RuntimeChanged || rtSync.installed["clickhouse"] != "0.2.0" {
		t.Fatalf("sync upgrade: res=%+v err=%v installed=%+v", res, err, rtSync.installed)
	}
	// Downgrade is refused.
	if _, err := s.InstallRuntimeGitHub(ctx, m010, true); !errors.Is(err, domain.ErrDowngradeRefused) {
		t.Fatalf("downgrade = %v, want ErrDowngradeRefused", err)
	}

	// Remove is refused while in use.
	usage.bases = []string{"ch-base"}
	usage.branches = []string{"ch-dev"}
	if err := s.Remove(ctx, "rt-clickhouse"); !errors.Is(err, domain.ErrInUse) || !strings.Contains(err.Error(), "ch-base") || !strings.Contains(err.Error(), "ch-dev") {
		t.Fatalf("remove while in use = %v, want ErrInUse naming base/branch", err)
	}

	// Once unused, Remove records Wanted=false and Sync deletes from disk.
	usage.bases, usage.branches = nil, nil
	if err := s.Remove(ctx, "rt-clickhouse"); err != nil {
		t.Fatalf("remove = %v", err)
	}
	// Forget refuses while still on disk.
	if err := s.Forget(ctx, "rt-clickhouse"); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("forget before sync removal = %v, want ErrConflict", err)
	}
	res, err = s.SyncReport(ctx)
	if err != nil || !res.Changed || !res.RuntimeChanged || rtSync.installed["clickhouse"] != "" {
		t.Fatalf("sync remove: res=%+v err=%v installed=%+v", res, err, rtSync.installed)
	}
	// Forget must still refuse if another cluster node still reports the runtime module loaded.
	s.Nodes = func(context.Context) ([]domain.Node, error) {
		return []domain.Node{
			{Name: "n1", Protocol: domain.ProtocolRuntimeModuleCluster},
			{Name: "n2", Protocol: domain.ProtocolRuntimeModuleCluster, RuntimeModules: []string{"rt-clickhouse 0.2.0"}},
		}, nil
	}
	if err := s.Forget(ctx, "rt-clickhouse"); !errors.Is(err, domain.ErrConflict) || !strings.Contains(err.Error(), "n2") {
		t.Fatalf("forget while peer holds module = %v, want ErrConflict naming n2", err)
	}
	s.Nodes = nil
	if err := s.Forget(ctx, "rt-clickhouse"); err != nil {
		t.Fatalf("forget after removal = %v", err)
	}
}

func TestInstallRuntimeGitHub_異常系とダウングレード防止と混在削除拒否(t *testing.T) {
	s, _ := newService(t)
	rtSync := &fakeRuntimeSync{installed: map[string]string{}}
	cache := &fakeArtifactCache{}
	usage := &fakeUsage{}
	s.RuntimeSync = rtSync
	s.Artifacts = cache
	s.Usage = usage

	// Invalid engine, missing metadata, upgrade when absent, source mismatch.
	if _, err := s.InstallRuntimeGitHub(ctx, domain.ModuleSpec{Name: "mysql"}, false); !errors.Is(err, domain.ErrInvalidModule) {
		t.Fatalf("mysql: %v", err)
	}
	noPrefix := sampleGitHubModule("0.1.0")
	noPrefix.Name = "clickhouse"
	if _, err := s.InstallRuntimeGitHub(ctx, noPrefix, false); !errors.Is(err, domain.ErrInvalidModule) {
		t.Fatalf("missing rt- prefix: %v, want ErrInvalidModule", err)
	}
	// Refuse overwriting a non-GitHub (APT/local) runtime module even with upgrade=true.
	sAPT, _ := newService(t)
	_ = sAPT.Store.PutModule(ctx, domain.ModuleSpec{
		Name: "rt-clickhouse", Version: "0.1.0", Wanted: true,
		Kind: domain.ModuleKindRuntime, Source: domain.SourceAPT,
	})
	if _, err := sAPT.InstallRuntimeGitHub(ctx, sampleGitHubModule("0.2.0"), true); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("overwrite APT module = %v, want ErrConflict", err)
	}
	if _, err := s.InstallRuntimeGitHub(ctx, domain.ModuleSpec{Name: "rt-clickhouse"}, false); !errors.Is(err, domain.ErrInvalidModule) {
		t.Fatalf("empty meta: %v", err)
	}
	if _, err := s.InstallRuntimeGitHub(ctx, sampleGitHubModule("0.1.0"), true); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("upgrade absent: %v", err)
	}
	m := sampleGitHubModule("0.1.0")
	if _, err := s.InstallRuntimeGitHub(ctx, m, false); err != nil {
		t.Fatal(err)
	}
	otherRepo := sampleGitHubModule("0.2.0")
	otherRepo.Repo = "github.com/other/repo"
	if _, err := s.InstallRuntimeGitHub(ctx, otherRepo, true); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("repo mismatch: %v", err)
	}

	// Pin KeyID & KeyFingerprint on upgrade; reject malformed URL/SHA256/size/key.
	swappedKey := sampleGitHubModule("0.2.0")
	swappedKey.KeyID = "evil-key"
	if _, err := s.InstallRuntimeGitHub(ctx, swappedKey, true); !errors.Is(err, domain.ErrKeyMismatch) {
		t.Fatalf("key_id swap: %v, want ErrKeyMismatch", err)
	}
	badURL := sampleGitHubModule("0.2.0")
	badURL.Assets["amd64"] = domain.ModuleAssetSpec{Name: "rt.tar.gz", URL: "http://127.0.0.1/rt.tar.gz", SHA256: badURL.Assets["amd64"].SHA256, Size: 10}
	if _, err := s.InstallRuntimeGitHub(ctx, badURL, true); !errors.Is(err, domain.ErrInvalidModule) {
		t.Fatalf("http asset url: %v, want ErrInvalidModule", err)
	}
	badPub := sampleGitHubModule("0.2.0")
	badPub.KeyFingerprint = "sha256:" + strings.Repeat("f", 64)
	if _, err := s.InstallRuntimeGitHub(ctx, badPub, true); !errors.Is(err, domain.ErrKeyMismatch) {
		t.Fatalf("fingerprint mismatch: %v, want ErrKeyMismatch", err)
	}

	// Remove checks protocol 34 and UsageChecker error.
	nodes := []domain.Node{{Name: "n1", Protocol: 33}}
	s.Nodes = func(context.Context) ([]domain.Node, error) { return nodes, nil }
	if err := s.Remove(ctx, "rt-clickhouse"); !errors.Is(err, domain.ErrClusterUpgrading) {
		t.Fatalf("remove mixed 0.4.5: %v", err)
	}
	nodes[0].Protocol = domain.ProtocolRuntimeModuleCluster
	usage.err = errors.New("usage check failed")
	if err := s.Remove(ctx, "rt-clickhouse"); err == nil {
		t.Fatal("expected usage check error")
	}
	usage.err = nil

	// SyncReport: ahead version does not downgrade; missing arch / cache / install errors record Failed.
	rtSync.installed["clickhouse"] = "0.9.0"
	res, err := s.SyncReport(ctx)
	if err != nil || len(res.Ahead) != 1 || res.Changed {
		t.Fatalf("ahead runtime: res=%+v err=%v", res, err)
	}
	delete(rtSync.installed, "clickhouse")
	s.Arch = "riscv64"
	if res, err := s.SyncReport(ctx); err == nil || len(res.Failed) != 1 {
		t.Fatalf("missing arch sync: res=%+v err=%v", res, err)
	}
	s.Arch = "amd64"
	cache.err = errors.New("download failed")
	if res, err := s.SyncReport(ctx); err == nil || len(res.Failed) != 1 {
		t.Fatalf("cache err sync: res=%+v err=%v", res, err)
	}
	cache.err = nil
	rtSync.installFn = func(context.Context, domain.ModuleSpec, string, bool) error { return errors.New("verify failed") }
	if res, err := s.SyncReport(ctx); err == nil || len(res.Failed) != 1 {
		t.Fatalf("install err sync: res=%+v err=%v", res, err)
	}
	rtSync.installFn = nil
	s.Artifacts = nil
	if res, err := s.SyncReport(ctx); err == nil || len(res.Failed) != 1 {
		t.Fatalf("nil artifacts sync: res=%+v err=%v", res, err)
	}
	s.Artifacts = cache
	_ = s.Remove(ctx, "rt-clickhouse")
	rtSync.installed["clickhouse"] = "0.1.0"
	rtSync.removeErr = errors.New("remove fail")
	if res, err := s.SyncReport(ctx); err == nil || len(res.Failed) != 1 {
		t.Fatalf("remove err sync: res=%+v err=%v", res, err)
	}
	s.RuntimeSync = nil
	if res, err := s.SyncReport(ctx); err == nil || len(res.Failed) != 1 {
		t.Fatalf("nil RuntimeSync sync: res=%+v err=%v", res, err)
	}
}

// A node that has just started reads the cluster record before it has caught
// up with the log, so the record is stale: acting on it installs or removes a
// package, which restarts the agent before it can catch up (a restart loop).
func TestSync_ログに追いつくまでaptに触れずAdoptも記録を書かない(t *testing.T) {
	s, apt := newService(t)
	_, _ = s.Install(ctx, "proxysql", "1.0")
	apt.ran = nil
	apt.installed["db-branch-auth"] = "0.1.6" // installed, and not (yet) in the stale record
	ready := false
	s.Ready = func(context.Context) bool { return ready }

	if res, err := s.SyncReport(ctx); !res.Skipped || res.Changed || err != nil || len(apt.ran) != 0 {
		t.Errorf("sync before catching up: %+v %v %v", res, err, apt.ran)
	}
	if err := s.Adopt(ctx); !errors.Is(err, module.ErrNotCaughtUp) {
		t.Errorf("adopt before catching up = %v, want ErrNotCaughtUp", err)
	}
	if list, _ := s.List(ctx); len(list) != 1 {
		t.Errorf("adopt wrote a record from a stale view: %+v", list)
	}

	ready = true
	if _, err := s.Sync(ctx); err != nil || len(apt.ran) != 1 {
		t.Errorf("sync after catching up: %v %v", err, apt.ran)
	}
	if err := s.Adopt(ctx); err != nil {
		t.Errorf("adopt after catching up: %v", err)
	}
}

func TestInstall_提供終了のモジュールは何も記録せず理由付きで断る(t *testing.T) {
	s, apt := newService(t)
	apt.candidates["db-branch-masking"] = "0.2.0"
	apt.candidates["db-branch-fsx"] = "0.2.0"
	for _, name := range []string{"anon", "greenmask", "greenmask-mysql", "masking", "diff"} {
		for _, version := range []string{"", "0.2.0"} {
			if _, err := s.Install(ctx, name, version); !errors.Is(err, domain.ErrModuleDiscontinued) {
				t.Errorf("Install(%q, %q) = %v, want ErrModuleDiscontinued", name, version, err)
			}
		}
	}
	if list, err := s.List(ctx); err != nil || len(list) != 0 {
		t.Errorf("a refused install recorded %v %v", list, err)
	}
	// fsx was restored and can be installed again.
	if m, err := s.Install(ctx, "fsx", ""); err != nil || !m.Wanted || m.Name != "fsx" || m.Version != "0.2.0" {
		t.Errorf("Install(fsx) = %+v %v", m, err)
	}
}
