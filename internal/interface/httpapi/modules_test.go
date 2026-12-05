package httpapi_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/interface/httpapi"
	"github.com/db-branch/db-branch/pkg/ext"
)

type fakeModules struct {
	specs      []domain.ModuleSpec
	available  map[string]string
	err        error
	installErr error
	forgetErr  error
	availErr   error
	rtErr      error
	rtCalls    int
	lastRT     domain.ModuleSpec
	lastUpd    bool
}

func (f *fakeModules) ListedAvailable(context.Context) (map[string]string, error) {
	if f.available != nil {
		return f.available, f.availErr
	}
	return map[string]string{"proxysql": "ProxySQL routing", "audit": "Audit trail"}, f.availErr
}

func (f *fakeModules) Install(_ context.Context, name, version string) (domain.ModuleSpec, error) {
	if f.installErr != nil {
		return domain.ModuleSpec{}, f.installErr
	}
	if name == "Bad" {
		return domain.ModuleSpec{}, domain.ErrInvalidModule
	}
	if version == "" {
		version = "1.0"
	}
	m := domain.ModuleSpec{Name: name, Version: version, Wanted: true}
	f.specs = append(f.specs, m)
	return m, f.err
}

func (f *fakeModules) Remove(_ context.Context, name string) error {
	for i := range f.specs {
		if f.specs[i].Name == name {
			f.specs[i].Wanted = false
			return f.err
		}
	}
	return domain.ErrNotFound
}

func (f *fakeModules) List(context.Context) ([]domain.ModuleSpec, error) { return f.specs, f.err }

func (f *fakeModules) Forget(_ context.Context, name string) error {
	if f.forgetErr != nil {
		return f.forgetErr
	}
	for i := range f.specs {
		if f.specs[i].Name == name {
			if f.specs[i].Wanted {
				return domain.ErrConflict
			}
			f.specs = append(f.specs[:i], f.specs[i+1:]...)
			return f.err
		}
	}
	return domain.ErrNotFound
}

func (f *fakeModules) InstallRuntimeGitHub(_ context.Context, m domain.ModuleSpec, upgrade bool) (domain.ModuleSpec, error) {
	f.rtCalls++
	f.lastRT = m
	f.lastUpd = upgrade
	if f.rtErr != nil {
		return domain.ModuleSpec{}, f.rtErr
	}
	if f.err != nil {
		return domain.ModuleSpec{}, f.err
	}
	m.Kind = domain.ModuleKindRuntime
	m.Source = domain.SourceGitHub
	m.Wanted = true
	for i := range f.specs {
		if f.specs[i].Name == m.Name {
			f.specs[i] = m
			return m, nil
		}
	}
	f.specs = append(f.specs, m)
	return m, nil
}

func TestModules_有効化と一覧と無効化(t *testing.T) {
	f, c := remoteFixture(t)
	if resp, _ := f.do(t, "GET", "/v1/modules", nil); resp.StatusCode != 503 {
		t.Errorf("without admin: %d", resp.StatusCode)
	}
	mods := &fakeModules{}
	f.srv.ModuleAdmin = mods
	c.status = httpapi.ClusterStatus{Mode: "cluster", Nodes: []httpapi.NodeStatus{{Name: "n1", Modules: []string{"proxysql 1.0"}},
		{Name: "n2", Modules: []string{"proxysql 0.9"}, ModuleProblems: map[string]string{"proxysql": "licence expired"}}}}
	resp, body := f.do(t, "POST", "/v1/modules", map[string]any{"name": "proxysql"})
	if resp.StatusCode != 200 || body["version"] != "1.0" {
		t.Fatalf("install: %d %v", resp.StatusCode, body)
	}
	_, body = f.do(t, "GET", "/v1/modules", nil)
	item := body["items"].([]any)[0].(map[string]any)
	nodes := item["nodes"].([]any)
	n1, n2 := nodes[0].(map[string]any), nodes[1].(map[string]any)
	if item["wanted"] != true || n1["current"] != true || n2["current"] != false || n2["loaded"] != "0.9" || n2["problem"] != "licence expired" || body["available"].(map[string]any)["audit"] != "Audit trail" {
		t.Errorf("list = %v", body)
	}
	if v, ok := body["next_cursor"]; !ok || v != nil {
		t.Errorf("modules next_cursor = %v (present=%v), want null", v, ok)
	}
	mods.availErr = errors.New("offline")
	if _, body := f.do(t, "GET", "/v1/modules", nil); len(body["available"].(map[string]any)) != 0 {
		t.Errorf("offline: %v", body["available"])
	}
	mods.availErr = nil
	if resp, _ := f.do(t, "POST", "/v1/modules", map[string]any{"name": "Bad"}); resp.StatusCode != 400 {
		t.Errorf("bad name: %d", resp.StatusCode)
	}
	if resp, _ := f.do(t, "DELETE", "/v1/modules/proxysql", nil); resp.StatusCode != 204 {
		t.Errorf("remove: %d", resp.StatusCode)
	}
	if resp, _ := f.do(t, "DELETE", "/v1/modules/nope", nil); resp.StatusCode != 404 {
		t.Errorf("remove missing: %d", resp.StatusCode)
	}
	mods.err = errors.New("raft down")
	if resp, _ := f.do(t, "GET", "/v1/modules", nil); resp.StatusCode != 500 {
		t.Errorf("list failure: %d", resp.StatusCode)
	}
	f.srv.ModuleAdmin = nil
	for _, m := range []string{"POST", "DELETE"} {
		if resp, _ := f.do(t, m, "/v1/modules/x", map[string]any{"name": "x"}); resp.StatusCode != 503 && resp.StatusCode != 405 {
			t.Errorf("%s without admin: %d", m, resp.StatusCode)
		}
	}
}

func TestModules_単一ノードではこのノードの読み込み状況を返す(t *testing.T) {
	f := newFixture(t)
	f.srv.ModuleAdmin = &fakeModules{specs: []domain.ModuleSpec{{Name: "proxysql", Version: "1.0", Wanted: true}}}
	f.srv.Modules = []string{"proxysql 1.0"}
	f.srv.ModuleProblems = func() map[string]string { return map[string]string{"proxysql": "no licence"} }
	_, body := f.do(t, "GET", "/v1/modules", nil)
	n := body["items"].([]any)[0].(map[string]any)["nodes"].([]any)[0].(map[string]any)
	if n["node"] != "node1" || n["current"] != true || n["problem"] != "no licence" {
		t.Errorf("nodes = %v", n)
	}
	if resp, _ := f.do(t, "POST", "/v1/modules", map[string]any{"name": "x", "extra": 1}); resp.StatusCode != 400 {
		t.Errorf("bad body: %d", resp.StatusCode)
	}
}

func Testモジュールが揃わないノードは確認以外を断る(t *testing.T) {
	f := newFixture(t)
	f.srv.PendingModules = func() []string { return []string{"auth"} }
	cookie, csrf := login(t, f)
	h := f.srv.Handler(false)
	resp, body := send(t, h, "GET", "/v1/branches", nil, withSession(cookie, csrf))
	if resp.StatusCode != 503 || errCode(body) != "modules_pending" {
		t.Errorf("branches: %d %v", resp.StatusCode, body)
	}
	if resp, _ := send(t, h, "GET", "/v1/cluster", nil, withSession(cookie, csrf)); resp.StatusCode != 200 {
		t.Errorf("cluster status stays readable: %d", resp.StatusCode)
	}
	if resp, _ := f.do(t, "GET", "/v1/branches", nil); resp.StatusCode != 200 {
		t.Errorf("the local socket stays usable: %d", resp.StatusCode)
	}
	_ = http.StatusOK
}

func TestModules_一覧にランタイムモジュールの種類と配布元を出す(t *testing.T) {
	f, c := remoteFixture(t)
	mods := &fakeModules{specs: []domain.ModuleSpec{
		{Name: "auth", Version: "1.0", Wanted: true},
		{Name: "rt-clickhouse", Version: "0.3.0", Wanted: true, Kind: domain.ModuleKindRuntime, Source: domain.SourceLocal},
	}}
	f.srv.ModuleAdmin = mods
	c.status = httpapi.ClusterStatus{Mode: "single", Nodes: []httpapi.NodeStatus{{Name: "n1"}}}
	_, body := f.do(t, "GET", "/v1/modules", nil)
	items := body["items"].([]any)
	plain, rt := items[0].(map[string]any), items[1].(map[string]any)
	if _, has := plain["kind"]; has {
		t.Errorf("a plain module shows a kind: %v", plain)
	}
	if rt["kind"] != "runtime" || rt["source"] != "local" || rt["name"] != "rt-clickhouse" {
		t.Errorf("runtime module = %v", rt)
	}
}

func TestModules_忘却APIのステータスコードと認可と監査(t *testing.T) {
	f := newFixture(t)
	sink := &recordingSink{}
	f.srv.Ext.Authenticator = moduleAuth{}
	f.srv.Ext.Authorizer = viewerReadsOnly{}
	f.srv.Ext.AuditSink = sink
	mods := &fakeModules{specs: []domain.ModuleSpec{
		{Name: "proxysql", Version: "1.0", Wanted: true},
		{Name: "audit", Version: "1.0", Wanted: false},
	}}
	f.srv.ModuleAdmin = mods

	// Non-admin (viewer) is denied with 403 and audited as denied.
	h := f.srv.Handler(false)
	if resp, _ := send(t, h, "POST", "/v1/modules/audit/forget", nil, bearer("t-viewer")); resp.StatusCode != 403 {
		t.Fatalf("viewer forget: %d, want 403", resp.StatusCode)
	}

	// Still wanted -> 409 conflict.
	if resp, body := send(t, h, "POST", "/v1/modules/proxysql/forget", nil, bearer("t-admin")); resp.StatusCode != 409 || errCode(body) != "conflict" {
		t.Fatalf("wanted forget: %d %v, want 409 conflict", resp.StatusCode, body)
	}

	// Missing -> 404 not_found.
	if resp, body := send(t, h, "POST", "/v1/modules/nope/forget", nil, bearer("t-admin")); resp.StatusCode != 404 || errCode(body) != "not_found" {
		t.Fatalf("missing forget: %d %v, want 404 not_found", resp.StatusCode, body)
	}

	// Cluster upgrading -> 503 cluster_upgrading.
	mods.forgetErr = domain.ErrClusterUpgrading
	if resp, body := send(t, h, "POST", "/v1/modules/audit/forget", nil, bearer("t-admin")); resp.StatusCode != 503 || errCode(body) != "cluster_upgrading" {
		t.Fatalf("upgrading forget: %d %v, want 503 cluster_upgrading", resp.StatusCode, body)
	}
	mods.forgetErr = nil

	// Works even while other modules are pending (module.* is exempt).
	f.srv.PendingModules = func() []string { return []string{"auth"} }
	if resp, _ := send(t, h, "POST", "/v1/modules/audit/forget", nil, bearer("t-admin")); resp.StatusCode != 204 {
		t.Fatalf("removed forget: %d, want 204", resp.StatusCode)
	}
	if len(mods.specs) != 1 || mods.specs[0].Name != "proxysql" {
		t.Errorf("specs after forget = %+v", mods.specs)
	}

	// Audit events recorded for module.forget (denied, failed, ok).
	actions := sink.actions()
	wantEvents := []string{
		"module.forget:token:viewer:module/audit:denied",
		"module.forget:token:admin:module/proxysql:failed",
		"module.forget:token:admin:module/audit:ok",
	}
	for _, want := range wantEvents {
		found := false
		for _, got := range actions {
			if got == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing audit event %q in %v", want, actions)
		}
	}

	// Without ModuleAdmin -> 503 not_initialized.
	f.srv.ModuleAdmin = nil
	if resp, body := f.do(t, "POST", "/v1/modules/audit/forget", nil); resp.StatusCode != 503 || errCode(body) != "not_initialized" {
		t.Errorf("without admin: %d %v", resp.StatusCode, body)
	}
}

func TestModules_一覧外モジュールはavailableから隠れるが記録済みitemsと名前指定installは維持される(t *testing.T) {
	f, c := remoteFixture(t)
	c.status = httpapi.ClusterStatus{Mode: "single", Nodes: []httpapi.NodeStatus{{Name: "n1", Modules: []string{"diff 0.2.0"}}}}
	mods := &fakeModules{
		available: domain.FilterListedModules(map[string]string{
			"audit":    "Audit trail",
			"auth":     "Auth",
			"history":  "History",
			"proxysql": "ProxySQL",
			"diff":     "Branch diff",
			"masking":  "Masking",
		}, ""),
		specs: []domain.ModuleSpec{
			{Name: "diff", Version: "0.2.0", Wanted: true},
			{Name: "masking", Version: "0.1.0", Wanted: false},
		},
	}
	f.srv.ModuleAdmin = mods

	resp, body := f.do(t, "GET", "/v1/modules", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GET /v1/modules = %d", resp.StatusCode)
	}
	avail := body["available"].(map[string]any)
	if _, ok := avail["diff"]; ok {
		t.Errorf("diff should be hidden from available: %v", avail)
	}
	if _, ok := avail["masking"]; ok {
		t.Errorf("masking should be hidden from available: %v", avail)
	}
	if len(avail) != 4 {
		t.Errorf("available len = %d, want 4 (%v)", len(avail), avail)
	}

	// Recorded/installed unlisted modules remain in items (both wanted and removed).
	items := body["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("items = %v, want 2 recorded modules", items)
	}

	// Installing an unlisted module by name still works.
	resp, body = f.do(t, "POST", "/v1/modules", map[string]any{"name": "anon"})
	if resp.StatusCode != 200 || body["name"] != "anon" || body["wanted"] != true {
		t.Errorf("install unlisted = %d %v", resp.StatusCode, body)
	}
}

func TestModules_既定4つ以外はbetaとbeta_availableを返す(t *testing.T) {
	f, c := remoteFixture(t)
	c.status = httpapi.ClusterStatus{Mode: "single", Nodes: []httpapi.NodeStatus{{Name: "n1"}}}
	mods := &fakeModules{
		available: map[string]string{
			"audit":    "Audit trail",
			"auth":     "Auth",
			"labs":     "Labs",
			"extra":    "Extra",
			"proxysql": "ProxySQL",
		},
		specs: []domain.ModuleSpec{
			{Name: "audit", Version: "1.0", Wanted: true},
			{Name: "labs", Version: "0.2.0", Wanted: true},
			{Name: "extra", Version: "0.1.0", Wanted: false},
		},
	}
	f.srv.ModuleAdmin = mods

	resp, body := f.do(t, "GET", "/v1/modules", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GET /v1/modules = %d", resp.StatusCode)
	}
	items := body["items"].([]any)
	byName := map[string]map[string]any{}
	for _, it := range items {
		m := it.(map[string]any)
		byName[m["name"].(string)] = m
	}
	if _, has := byName["audit"]["beta"]; has {
		t.Errorf("default module audit must not have beta=true: %v", byName["audit"])
	}
	if byName["labs"]["beta"] != true || byName["extra"]["beta"] != true {
		t.Errorf("non-default items must have beta=true: labs=%v extra=%v", byName["labs"], byName["extra"])
	}
	gotBetaAvail, _ := body["beta_available"].([]any)
	if len(gotBetaAvail) != 2 || gotBetaAvail[0] != "extra" || gotBetaAvail[1] != "labs" {
		t.Errorf("beta_available = %v, want [extra labs]", body["beta_available"])
	}

	// When only default modules are in available and items, beta_available is omitted.
	mods.available = map[string]string{"audit": "Audit", "proxysql": "ProxySQL"}
	mods.specs = []domain.ModuleSpec{{Name: "audit", Version: "1.0", Wanted: true}}
	_, body = f.do(t, "GET", "/v1/modules", nil)
	if _, has := body["beta_available"]; has {
		t.Errorf("beta_available should be omitted when none are beta: %v", body["beta_available"])
	}
}

func TestActiveModules_動的コールバックがcapabilitiesとmodulesとmetricsに反映される(t *testing.T) {
	f := newFixture(t)
	mods := []string{"proxysql 0.4.3"}
	f.srv.ActiveModules = func() []string { return mods }
	f.srv.ModuleAdmin = &fakeModules{specs: []domain.ModuleSpec{
		{Name: "auth", Version: "0.1.4", Wanted: true},
		{Name: "proxysql", Version: "0.4.3", Wanted: true},
	}}

	_, caps := f.do(t, "GET", "/v1/capabilities", nil)
	if got := caps["modules"].([]any); len(got) != 1 || got[0] != "proxysql 0.4.3" {
		t.Fatalf("capabilities modules = %v", got)
	}
	_, list := f.do(t, "GET", "/v1/modules", nil)
	items := list["items"].([]any)
	if len(items) != 2 || items[0].(map[string]any)["nodes"].([]any)[0].(map[string]any)["loaded"] != "" {
		t.Fatalf("initial /v1/modules items = %v", items)
	}

	// Simulate auth recovering via retry.
	mods = []string{"proxysql 0.4.3", "auth 0.1.4"}
	_, caps = f.do(t, "GET", "/v1/capabilities", nil)
	if got := caps["modules"].([]any); len(got) != 2 || got[1] != "auth 0.1.4" {
		t.Fatalf("recovered capabilities modules = %v", got)
	}
	_, list = f.do(t, "GET", "/v1/modules", nil)
	items = list["items"].([]any)
	authNode := items[0].(map[string]any)["nodes"].([]any)[0].(map[string]any)
	if authNode["loaded"] != "0.1.4" || authNode["current"] != true {
		t.Errorf("recovered auth node = %v", authNode)
	}
	_, cluster := f.do(t, "GET", "/v1/cluster", nil)
	nodeMods := cluster["nodes"].([]any)[0].(map[string]any)["modules"].([]any)
	if len(nodeMods) != 2 || nodeMods[1] != "auth 0.1.4" {
		t.Errorf("/v1/cluster node modules = %v", nodeMods)
	}
}

func TestRuntimeModules_クラスター同期の一覧と導入と拒否(t *testing.T) {
	f, c := remoteFixture(t)
	chSpec := domain.ModuleSpec{
		Name:           "rt-clickhouse",
		Version:        "0.1.0",
		Wanted:         true,
		Kind:           domain.ModuleKindRuntime,
		Source:         domain.SourceGitHub,
		Repo:           "db-branch/db-branch-rt-clickhouse",
		Tag:            "v0.1.0",
		KeyID:          "k1",
		KeyFingerprint: "SHA256:abc",
		PublicKey:      "ssh-ed25519 AAAA k1",
		Assets: map[string]domain.ModuleAssetSpec{
			"amd64": {Name: "rt.tar.gz", URL: "https://example.invalid/rt.tar.gz", SHA256: "00", Size: 12},
		},
	}

	// Without ModuleAdmin -> 503.
	if resp, _ := f.do(t, "POST", "/v1/modules/runtime", map[string]any{"spec": chSpec}); resp.StatusCode != 503 {
		t.Fatalf("POST without ModuleAdmin = %d, want 503", resp.StatusCode)
	}

	mods := &fakeModules{}
	f.srv.ModuleAdmin = mods

	// Install cluster-synced runtime module.
	resp, body := f.do(t, "POST", "/v1/modules/runtime", map[string]any{"spec": chSpec})
	if resp.StatusCode != 200 || mods.rtCalls != 1 || body["repo"] != chSpec.Repo || body["tag"] != "v0.1.0" {
		t.Fatalf("POST /v1/modules/runtime = %d %v", resp.StatusCode, body)
	}

	// GET /v1/modules reports RuntimeModules per node and runtime metadata.
	c.status = httpapi.ClusterStatus{
		Mode: "cluster",
		Nodes: []httpapi.NodeStatus{
			{Name: "n1", RuntimeModules: []string{"rt-clickhouse 0.1.0"}},
			{Name: "n2", ModuleProblems: map[string]string{"rt-clickhouse": "checksum mismatch"}},
		},
	}
	resp, list := f.do(t, "GET", "/v1/modules", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GET /v1/modules = %d", resp.StatusCode)
	}
	item := list["items"].([]any)[0].(map[string]any)
	if item["repo"] != chSpec.Repo || item["tag"] != "v0.1.0" || item["key_id"] != "k1" {
		t.Errorf("module item metadata = %v", item)
	}
	nodes := item["nodes"].([]any)
	n1, n2 := nodes[0].(map[string]any), nodes[1].(map[string]any)
	if n1["loaded"] != "0.1.0" || n1["current"] != true {
		t.Errorf("n1 = %v, want loaded 0.1.0 current", n1)
	}
	if n2["loaded"] != "" || n2["current"] != false || n2["problem"] != "checksum mismatch" {
		t.Errorf("n2 = %v, want unloaded + problem", n2)
	}

	// Upgrade succeeds with upgrade=true.
	chSpec.Version = "0.2.0"
	chSpec.Tag = "v0.2.0"
	resp, body = f.do(t, "POST", "/v1/modules/runtime", map[string]any{"spec": chSpec, "upgrade": true})
	if resp.StatusCode != 200 || !mods.lastUpd || body["version"] != "0.2.0" {
		t.Fatalf("upgrade = %d upd=%v %v", resp.StatusCode, mods.lastUpd, body)
	}

	// Mixed 0.4.5 cluster -> 503 cluster_upgrading.
	mods.rtErr = domain.ErrClusterUpgrading
	resp, body = f.do(t, "POST", "/v1/modules/runtime", map[string]any{"spec": chSpec, "upgrade": true})
	if resp.StatusCode != 503 || errCode(body) != "cluster_upgrading" {
		t.Errorf("mixed cluster = %d %v, want 503 cluster_upgrading", resp.StatusCode, body)
	}

	// Already installed -> 409 conflict.
	mods.rtErr = domain.ErrAlreadyInstalled
	resp, body = f.do(t, "POST", "/v1/modules/runtime", map[string]any{"spec": chSpec})
	if resp.StatusCode != 409 || errCode(body) != "conflict" {
		t.Errorf("already installed = %d %v, want 409 conflict", resp.StatusCode, body)
	}
	mods.rtErr = nil

	// Remove refused when engine is in use -> 409 in_use.
	mods.err = domain.ErrInUse
	resp, body = f.do(t, "DELETE", "/v1/modules/rt-clickhouse", nil)
	if resp.StatusCode != 409 || errCode(body) != "in_use" {
		t.Errorf("delete in use = %d %v, want 409 in_use", resp.StatusCode, body)
	}
	mods.err = nil

	// Remove succeeds -> re-enable via POST /v1/modules re-uses InstallRuntimeGitHub.
	if resp, _ := f.do(t, "DELETE", "/v1/modules/rt-clickhouse", nil); resp.StatusCode != 204 {
		t.Fatalf("DELETE = %d, want 204", resp.StatusCode)
	}
	// Non-empty conflicting version via POST /v1/modules on GitHub runtime must be rejected (not fall back to APT).
	resp, _ = f.do(t, "POST", "/v1/modules", map[string]any{"name": "rt-clickhouse", "version": "9.9.9"})
	if resp.StatusCode != 400 {
		t.Errorf("POST /v1/modules with explicit version on SourceGitHub = %d, want 400", resp.StatusCode)
	}

	callsBefore := mods.rtCalls
	resp, body = f.do(t, "POST", "/v1/modules", map[string]any{"name": "rt-clickhouse"})
	if resp.StatusCode != 200 || mods.rtCalls != callsBefore+1 || body["wanted"] != true {
		t.Errorf("re-enable via POST /v1/modules = %d calls=%d->%d body=%v", resp.StatusCode, callsBefore, mods.rtCalls, body)
	}
}

func TestActiveRuntimeModules_単一ノードでclusterとmodulesに反映される(t *testing.T) {
	f := newFixture(t)
	rtMods := []string{"rt-clickhouse 0.1.0"}
	f.srv.ActiveRuntimeModules = func() []string { return rtMods }
	f.srv.ModuleAdmin = &fakeModules{specs: []domain.ModuleSpec{
		{Name: "rt-clickhouse", Version: "0.1.0", Wanted: true, Kind: domain.ModuleKindRuntime, Source: domain.SourceGitHub},
	}}

	_, list := f.do(t, "GET", "/v1/modules", nil)
	node := list["items"].([]any)[0].(map[string]any)["nodes"].([]any)[0].(map[string]any)
	if node["loaded"] != "0.1.0" || node["current"] != true {
		t.Errorf("single node runtime module = %v", node)
	}
	_, cluster := f.do(t, "GET", "/v1/cluster", nil)
	gotRT := cluster["nodes"].([]any)[0].(map[string]any)["runtime_modules"].([]any)
	if len(gotRT) != 1 || gotRT[0] != "rt-clickhouse 0.1.0" {
		t.Errorf("/v1/cluster runtime_modules = %v", gotRT)
	}
}

// attackerSpec is a runtime module spec signed by a key the nodes never
// approved, pointing at a URL the attacker controls.
func attackerSpec() domain.ModuleSpec {
	return domain.ModuleSpec{
		Name: "rt-evil", Version: "6.6.6", Wanted: true,
		Kind: domain.ModuleKindRuntime, Source: domain.SourceGitHub,
		Repo: "attacker/rt-evil", Tag: "v6.6.6", KeyID: "evil",
		KeyFingerprint: "SHA256:evil", PublicKey: "ssh-ed25519 AAAA evil",
		Assets: map[string]domain.ModuleAssetSpec{
			"amd64": {Name: "rt.tar.gz", URL: "https://attacker.invalid/rt.tar.gz", SHA256: "00", Size: 1},
		},
	}
}

func TestRuntimeModules_登録はノード上のソケットからだけ受け付ける(t *testing.T) {
	body := map[string]any{"spec": attackerSpec()}

	t.Run("リモートの管理者トークンでは自作の鍵とURLのspecを記録できない", func(t *testing.T) {
		f := newFixture(t)
		mods := &fakeModules{}
		f.srv.ModuleAdmin = mods
		f.srv.Ext = ext.Module{Authenticator: moduleAuth{}}
		resp, out := send(t, f.srv.Handler(false), "POST", "/v1/modules/runtime", body, bearer("t-admin"))
		if resp.StatusCode != 403 || errCode(out) != "socket_only" || mods.rtCalls != 0 {
			t.Errorf("remote admin token: %d %v calls=%d, want 403 socket_only and no install", resp.StatusCode, out, mods.rtCalls)
		}
	})

	t.Run("リモートのコンソールのセッションでも拒否される", func(t *testing.T) {
		f := newFixture(t)
		mods := &fakeModules{}
		f.srv.ModuleAdmin = mods
		cookie, csrf := login(t, f)
		resp, out := send(t, f.srv.Handler(false), "POST", "/v1/modules/runtime", body, withSession(cookie, csrf))
		if resp.StatusCode != 403 || errCode(out) != "socket_only" || mods.rtCalls != 0 {
			t.Errorf("remote session: %d %v calls=%d", resp.StatusCode, out, mods.rtCalls)
		}
	})

	t.Run("SSOのadminでも拒否される", func(t *testing.T) {
		f := newFixture(t)
		mods := &fakeModules{}
		f.srv.ModuleAdmin = mods
		f.srv.Ext = ext.Module{Authenticator: moduleAuth{}}
		resp, out := send(t, f.srv.Handler(false), "POST", "/v1/modules/runtime", body, func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer t-sso-admin")
		})
		if resp.StatusCode == 200 || mods.rtCalls != 0 {
			t.Errorf("sso admin: %d %v calls=%d", resp.StatusCode, out, mods.rtCalls)
		}
	})

	t.Run("branchesスコープのトークンでは拒否される", func(t *testing.T) {
		f := newFixture(t)
		mods := &fakeModules{}
		f.srv.ModuleAdmin = mods
		f.srv.Ext = ext.Module{Authenticator: moduleAuth{}}
		resp, out := send(t, f.srv.Handler(false), "POST", "/v1/modules/runtime", body, func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer t-branches")
		})
		if resp.StatusCode == 200 || mods.rtCalls != 0 {
			t.Errorf("branches token: %d %v calls=%d", resp.StatusCode, out, mods.rtCalls)
		}
	})

	t.Run("ノード間転送の経路に載せても拒否される", func(t *testing.T) {
		f := newFixture(t)
		mods := &fakeModules{}
		f.srv.ModuleAdmin = mods
		resp, out := send(t, f.srv.Handler(true), "POST", "/v1/modules/runtime", body, func(r *http.Request) {
			r.Header.Set("X-Db-Branch-Forwarded", "n2")
			r.Header.Set("X-Db-Branch-Principal", `{"id":"local","name":"local","roles":["admin"]}`)
		})
		if resp.StatusCode != 403 || errCode(out) != "socket_only" || mods.rtCalls != 0 {
			t.Errorf("forwarded: %d %v calls=%d", resp.StatusCode, out, mods.rtCalls)
		}
	})

	t.Run("ローカルソケットからは従来どおり記録される", func(t *testing.T) {
		f := newFixture(t)
		mods := &fakeModules{}
		f.srv.ModuleAdmin = mods
		resp, out := f.do(t, "POST", "/v1/modules/runtime", body)
		if resp.StatusCode != 200 || mods.rtCalls != 1 || mods.lastRT.Name != "rt-evil" {
			t.Errorf("local: %d %v calls=%d", resp.StatusCode, out, mods.rtCalls)
		}
	})
}

func TestRuntimeModules_POST_v1_modulesはRaftにあるspec以外の値を外から差し込めない(t *testing.T) {
	f := newFixture(t)
	recorded := attackerSpec()
	recorded.Name, recorded.Repo, recorded.KeyID, recorded.PublicKey = "rt-clickhouse", "db-branch/db-branch-rt-clickhouse", "k1", "ssh-ed25519 AAAA k1"
	recorded.Assets = map[string]domain.ModuleAssetSpec{"amd64": {Name: "rt.tar.gz", URL: "https://example.invalid/rt.tar.gz", SHA256: "00", Size: 12}}
	mods := &fakeModules{specs: []domain.ModuleSpec{recorded}}
	f.srv.ModuleAdmin = mods

	// Extra fields (key, URL, spec) smuggled into the body are rejected or ignored.
	f.do(t, "POST", "/v1/modules", map[string]any{
		"name": "rt-clickhouse", "spec": attackerSpec(), "public_key": "ssh-ed25519 AAAA evil", "url": "https://attacker.invalid/x",
	})
	if mods.rtCalls > 1 || (mods.rtCalls == 1 && (mods.lastRT.PublicKey != recorded.PublicKey || mods.lastRT.Repo != recorded.Repo ||
		mods.lastRT.Assets["amd64"].URL != recorded.Assets["amd64"].URL)) {
		t.Errorf("reinstall used %+v, want only the recorded spec", mods.lastRT)
	}
}

func TestModules_提供終了のモジュールはdiscontinuedを付けbetaにしない(t *testing.T) {
	f, c := remoteFixture(t)
	c.status = httpapi.ClusterStatus{Mode: "single", Nodes: []httpapi.NodeStatus{{Name: "n1"}}}
	f.srv.ModuleAdmin = &fakeModules{specs: []domain.ModuleSpec{
		{Name: "audit", Version: "1.0", Wanted: true},
		{Name: "fsx", Version: "0.2.0", Wanted: true},
		{Name: "masking", Version: "0.2.0", Wanted: true},
	}}
	_, body := f.do(t, "GET", "/v1/modules", nil)
	byName := map[string]map[string]any{}
	for _, it := range body["items"].([]any) {
		m := it.(map[string]any)
		byName[m["name"].(string)] = m
	}
	if byName["masking"]["discontinued"] != true {
		t.Errorf("masking must be marked discontinued: %v", byName["masking"])
	}
	if _, has := byName["masking"]["beta"]; has {
		t.Errorf("a discontinued module is not beta: %v", byName["masking"])
	}
	if byName["fsx"]["beta"] != true {
		t.Errorf("fsx must be marked beta: %v", byName["fsx"])
	}
	if _, has := byName["fsx"]["discontinued"]; has {
		t.Errorf("fsx is offered again: %v", byName["fsx"])
	}
	if _, has := byName["audit"]["discontinued"]; has {
		t.Errorf("audit is still offered: %v", byName["audit"])
	}
}

func TestModules_提供終了のモジュールのインストールは410で断る(t *testing.T) {
	f, c := remoteFixture(t)
	c.status = httpapi.ClusterStatus{Mode: "single", Nodes: []httpapi.NodeStatus{{Name: "n1"}}}
	f.srv.ModuleAdmin = &fakeModules{installErr: fmt.Errorf("%w: gone", domain.ErrModuleDiscontinued)}
	resp, body := f.do(t, "POST", "/v1/modules", map[string]any{"name": "masking"})
	if resp.StatusCode != http.StatusGone || body["error"].(map[string]any)["code"] != "module_discontinued" {
		t.Fatalf("POST /v1/modules = %d %v", resp.StatusCode, body)
	}
}
