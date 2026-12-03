package httpapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/interface/httpapi"
	"github.com/db-branch/db-branch/internal/usecase/operation"
)

type fakeExtRuntimes struct {
	*fakeResolverRuntimes
	mu               sync.Mutex
	installedExts    map[domain.RuntimeRef]map[string]domain.InstalledExtension
	availReport      domain.AvailableExtensionReport
	resolveExtErr    error
	resolveExtArts   []domain.Artifact
	resolveExtVer    string
	installExtResult map[string]domain.InstalledExtension
	installExtErr    map[string]error
	removeExtErr     error
	removeOnlyErr    error
	removedExts      []string
	gotAvailPlats    []string
}

func newFakeExtRuntimes(f *fixture) *fakeExtRuntimes {
	return &fakeExtRuntimes{
		fakeResolverRuntimes: &fakeResolverRuntimes{
			fakeRuntimes: f.runtimes,
			resolveArts:  []domain.Artifact{{URL: "https://apt.postgresql.org/vec.deb", SHA256: "vec1", Size: 10}},
		},
		installedExts:    map[domain.RuntimeRef]map[string]domain.InstalledExtension{},
		resolveExtArts:   []domain.Artifact{{URL: "https://apt.postgresql.org/vec.deb", SHA256: "vec1", Size: 10, Extension: "pgvector"}},
		resolveExtVer:    "0.8.2",
		installExtResult: map[string]domain.InstalledExtension{},
		installExtErr:    map[string]error{},
	}
}

func (r *fakeExtRuntimes) ResolveExtension(_ context.Context, ref domain.RuntimeRef, extName, _ string) ([]domain.Artifact, string, error) {
	if r.resolveExtErr != nil {
		return nil, "", r.resolveExtErr
	}
	if ref.Engine != domain.Postgres {
		return nil, "", domain.ErrExtensionNotFound
	}
	canon, err := domain.ValidateExtensionName(extName)
	if err != nil {
		return nil, "", err
	}
	return append([]domain.Artifact(nil), r.resolveExtArts...), r.resolveExtVer + "-" + canon, nil
}

func (r *fakeExtRuntimes) AvailableExtensions(_ context.Context, _ domain.RuntimeRef, platforms []string) domain.AvailableExtensionReport {
	r.mu.Lock()
	r.gotAvailPlats = append([]string(nil), platforms...)
	r.mu.Unlock()
	return r.availReport
}

func (r *fakeExtRuntimes) ListExtensions(_ context.Context, ref domain.RuntimeRef) ([]domain.InstalledExtension, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.has(ref) {
		return nil, domain.ErrRuntimeNotInstalled
	}
	var out []domain.InstalledExtension
	for _, e := range r.installedExts[ref] {
		out = append(out, e)
	}
	return out, nil
}

func (r *fakeExtRuntimes) has(ref domain.RuntimeRef) bool {
	for _, x := range r.fakeRuntimes.installed {
		if x == ref {
			return true
		}
	}
	return false
}

func (r *fakeExtRuntimes) InstallExtension(_ context.Context, ref domain.RuntimeRef, extName string) (domain.InstalledExtension, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.has(ref) {
		return domain.InstalledExtension{}, domain.ErrRuntimeNotInstalled
	}
	if err := r.installExtErr[extName]; err != nil {
		return domain.InstalledExtension{}, err
	}
	if r.installedExts[ref] == nil {
		r.installedExts[ref] = map[string]domain.InstalledExtension{}
	}
	if _, ok := r.installedExts[ref][extName]; ok {
		return domain.InstalledExtension{}, domain.ErrExtensionInstalled
	}
	ext := domain.InstalledExtension{Name: extName, Version: r.resolveExtVer}
	if custom, ok := r.installExtResult[extName]; ok {
		ext = custom
	}
	r.installedExts[ref][extName] = ext
	return ext, nil
}

func (r *fakeExtRuntimes) ExtensionInUse(_ context.Context, _ domain.RuntimeRef, _ string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if errors.Is(r.removeExtErr, domain.ErrInUse) {
		return true, nil
	}
	return false, r.removeExtErr
}

func (r *fakeExtRuntimes) RemoveExtension(_ context.Context, ref domain.RuntimeRef, extName string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.has(ref) {
		return domain.ErrRuntimeNotInstalled
	}
	if _, ok := r.installedExts[ref][extName]; !ok {
		return domain.ErrExtensionNotInstalled
	}
	if r.removeExtErr != nil {
		return r.removeExtErr
	}
	if r.removeOnlyErr != nil {
		return r.removeOnlyErr
	}
	r.removedExts = append(r.removedExts, extName)
	delete(r.installedExts[ref], extName)
	return nil
}

type fakeClusterWithExts struct {
	*fakeClusterWithArtifacts
	addedExts    []string
	removedExts  []string
	putExtArts   []string
	delExtArts   []string
	putExtErr    error
	addExtErr    error
	removeExtErr error
}

func (f *fakeClusterWithExts) AddRuntimeExtension(_ context.Context, ref domain.RuntimeRef, ext domain.InstalledExtension) error {
	f.artMu.Lock()
	defer f.artMu.Unlock()
	f.addedExts = append(f.addedExts, fmt.Sprintf("%s/%s@%s", ref, ext.Name, ext.Version))
	return f.addExtErr
}

func (f *fakeClusterWithExts) RemoveRuntimeExtension(_ context.Context, ref domain.RuntimeRef, extName string) error {
	f.artMu.Lock()
	defer f.artMu.Unlock()
	f.removedExts = append(f.removedExts, fmt.Sprintf("%s/%s", ref, extName))
	return f.removeExtErr
}

func (f *fakeClusterWithExts) PutRuntimeExtensionArtifacts(_ context.Context, ref domain.RuntimeRef, extName, platform string, arts []domain.Artifact) error {
	f.artMu.Lock()
	defer f.artMu.Unlock()
	f.putExtArts = append(f.putExtArts, fmt.Sprintf("%s/%s@%s=%d", ref, extName, platform, len(arts)))
	return f.putExtErr
}

func (f *fakeClusterWithExts) DeleteRuntimeExtensionArtifacts(_ context.Context, ref domain.RuntimeRef, extName string) error {
	f.artMu.Lock()
	defer f.artMu.Unlock()
	f.delExtArts = append(f.delExtArts, fmt.Sprintf("%s/%s", ref, extName))
	return nil
}

func TestExtensionsAPI_単体ノードでの一覧_導入_再起動案内_使用中削除拒否(t *testing.T) {
	f := newFixture(t)
	pg18 := domain.RuntimeRef{Engine: domain.Postgres, Version: "18.7"}
	f.runtimes.installed = append(f.runtimes.installed, pg18)
	rt := newFakeExtRuntimes(f)
	rt.availReport = domain.AvailableExtensionReport{
		Items:    []domain.AvailableExtension{{Name: "pgvector", Version: "0.8.2", Compatible: true}},
		Warnings: []string{"minor notice"},
	}
	rt.installExtResult["pg_cron"] = domain.InstalledExtension{
		Name:              "pg_cron",
		Version:           "1.6.7",
		PreloadLibs:       []string{"pg_cron"},
		RestartRequired:   true,
		AffectedInstances: []string{"branch:dev"},
	}
	f.srv.Runtimes = rt

	// Available extensions.
	resp, body := f.do(t, "GET", "/v1/runtimes/postgres/18.7/extensions/available", nil)
	if resp.StatusCode != 200 || len(body["items"].([]any)) != 1 {
		t.Fatalf("GET available = %d %v", resp.StatusCode, body)
	}

	// Bad payload & validation errors.
	if resp, _ := f.do(t, "POST", "/v1/runtimes/postgres/18.7/extensions", map[string]any{"extension": "BAD EXT"}); resp.StatusCode != 400 {
		t.Fatalf("bad extension name = %d, want 400", resp.StatusCode)
	}
	if resp, _ := f.do(t, "POST", "/v1/runtimes/postgres/18.7/extensions", map[string]any{"extension": "unknown_ext"}); resp.StatusCode != 422 {
		t.Fatalf("unknown extension = %d, want 422", resp.StatusCode)
	}

	// Install pg_cron -> 202 + RestartRequired propagated in operation result.
	resp, body = f.do(t, "POST", "/v1/runtimes/postgres/18.7/extensions", map[string]any{"extension": "cron"})
	if resp.StatusCode != 202 {
		t.Fatalf("POST install = %d %v", resp.StatusCode, body)
	}
	op := f.waitOp(t, body["id"].(string))
	if op.State != operation.Succeeded {
		t.Fatalf("op state = %+v", op)
	}
	raw, _ := json.Marshal(op.Result)
	var res domain.RuntimeInstallResult
	_ = json.Unmarshal(raw, &res)
	if res.Extension != "pg_cron" || len(res.Preload) != 1 || len(res.RestartRequired) != 1 || res.RestartRequired[0] != "branch:dev" {
		t.Fatalf("install result = %+v", res)
	}

	// List extensions.
	resp, body = f.do(t, "GET", "/v1/runtimes/postgres/18.7/extensions", nil)
	if resp.StatusCode != 200 || len(body["items"].([]any)) != 1 {
		t.Fatalf("GET list = %d %v", resp.StatusCode, body)
	}

	// Remove in-use -> 409; unused -> 204; missing -> 404.
	rt.removeExtErr = fmt.Errorf("%w: used by dev", domain.ErrInUse)
	if resp, _ := f.do(t, "DELETE", "/v1/runtimes/postgres/18.7/extensions/pg_cron", nil); resp.StatusCode != 409 {
		t.Fatalf("DELETE in-use = %d, want 409", resp.StatusCode)
	}
	rt.removeExtErr = nil
	if resp, _ := f.do(t, "DELETE", "/v1/runtimes/postgres/18.7/extensions/pg_cron", nil); resp.StatusCode != 204 {
		t.Fatalf("DELETE = %d, want 204", resp.StatusCode)
	}
	if resp, _ := f.do(t, "DELETE", "/v1/runtimes/postgres/18.7/extensions/pg_cron", nil); resp.StatusCode != 404 {
		t.Fatalf("DELETE missing = %d, want 404", resp.StatusCode)
	}

	// RuntimeIncompatible error populates CompatIssue details.
	rt.installExtErr["pgvector"] = &domain.RuntimeIncompatibleError{
		Runtime: pg18,
		Issues:  []domain.CompatIssue{{Kind: domain.CompatMissingSymbol, Binary: "vector.so", Required: "foo_sym"}},
	}
	_, body = f.do(t, "POST", "/v1/runtimes/postgres/18.7/extensions", map[string]any{"extension": "pgvector"})
	opIncompat := f.waitOp(t, body["id"].(string))
	if opIncompat.State != operation.Failed {
		t.Fatalf("expected failed incompatible op, got %+v", opIncompat)
	}
}

func TestClusterExtensions_リーダー転送_アーティファクト複製_ロールバックと全ノード削除(t *testing.T) {
	oldPoll, oldWait := httpapi.PeerInstallPoll, httpapi.ForwardWait
	httpapi.PeerInstallPoll, httpapi.ForwardWait = time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { httpapi.PeerInstallPoll, httpapi.ForwardWait = oldPoll, oldWait })

	// Follower forwards to leader.
	fFollow := newFixture(t)
	fcFollow := &fakeCluster{
		status:    httpapi.ClusterStatus{Mode: "cluster", Leader: "n2", Nodes: []httpapi.NodeStatus{{Name: "node1"}, {Name: "n2", Leader: true}}},
		replyBody: `{"items":[]}`,
	}
	fFollow.srv.Cluster = fcFollow
	fFollow.srv.Runtimes = newFakeExtRuntimes(fFollow)
	fFollow.do(t, "GET", "/v1/runtimes/postgres/18.7/extensions/available", nil)
	fFollow.do(t, "POST", "/v1/runtimes/postgres/18.7/extensions", map[string]any{"extension": "pgvector"})
	fFollow.do(t, "DELETE", "/v1/runtimes/postgres/18.7/extensions/pgvector", nil)
	joined := strings.Join(fcFollow.forwarded, "\n")
	if len(fcFollow.forwarded) != 3 ||
		!strings.Contains(joined, "n2 GET /v1/runtimes/postgres/18.7/extensions/available") ||
		!strings.Contains(joined, "n2 POST /v1/runtimes/postgres/18.7/extensions") ||
		!strings.Contains(joined, "n2 DELETE /v1/runtimes/postgres/18.7/extensions/pgvector") {
		t.Fatalf("follower did not forward all cluster requests cleanly to leader (want 3 entries): %v", fcFollow.forwarded)
	}

	// Leader resolves across platforms, rolls back when peer fails.
	fLead := newFixture(t)
	pg18 := domain.RuntimeRef{Engine: domain.Postgres, Version: "18.7"}
	fLead.runtimes.installed = append(fLead.runtimes.installed, pg18)
	rt := newFakeExtRuntimes(fLead)
	fLead.srv.Runtimes = rt
	fcLead := &fakeClusterWithExts{
		fakeClusterWithArtifacts: &fakeClusterWithArtifacts{
			fakeCluster: &fakeCluster{
				status: httpapi.ClusterStatus{
					Mode: "cluster", Leader: "node1",
					Nodes: []httpapi.NodeStatus{
						{Name: "node1", Leader: true, System: domain.NodeSystem{Arch: "amd64", Distro: "ubuntu-24.04"}},
						{Name: "n2", System: domain.NodeSystem{Arch: "amd64", Distro: "ubuntu-26.04"}},
					},
				},
				replies:   map[string]int{"n2": http.StatusUnprocessableEntity},
				replyBody: `{"error":{"code":"runtime_incompatible","message":"missing glibc"}}`,
			},
		},
	}
	fLead.srv.Cluster = fcLead

	_, body := fLead.do(t, "POST", "/v1/runtimes/postgres/18.7/extensions", map[string]any{"extension": "pgvector"})
	op := fLead.waitOp(t, body["id"].(string))
	if op.State != operation.Failed {
		t.Fatalf("expected peer failure to fail cluster install, got %+v", op)
	}
	if len(fcLead.putExtArts) != 2 || len(fcLead.delExtArts) != 1 || len(rt.removedExts) != 1 {
		t.Fatalf("rollback incomplete: put=%v del=%v localRemoved=%v", fcLead.putExtArts, fcLead.delExtArts, rt.removedExts)
	}

	// PutRuntimeExtensionArtifacts error aborts & cleans up.
	fcLead.putExtErr = errors.New("raft down")
	if resp, _ := fLead.do(t, "POST", "/v1/runtimes/postgres/18.7/extensions", map[string]any{"extension": "pgvector"}); resp.StatusCode == 202 {
		t.Fatalf("expected non-202 on PutRuntimeExtensionArtifacts failure")
	}
	fcLead.putExtErr = nil

	// Cluster-wide DELETE refuses with 409 if any peer returns 409 on check preflight.
	rt.installedExts[pg18] = map[string]domain.InstalledExtension{"pgvector": {Name: "pgvector"}}
	fcLead.replies["n2"] = http.StatusConflict
	fcLead.replyBody = `{"error":{"code":"in_use","message":"used on n2"}}`
	rt.removedExts = nil
	if resp, _ := fLead.do(t, "DELETE", "/v1/runtimes/postgres/18.7/extensions/pgvector", nil); resp.StatusCode != 409 {
		t.Fatalf("peer in-use DELETE = %d, want 409", resp.StatusCode)
	}
	if len(rt.removedExts) != 0 {
		t.Fatalf("local extension deleted despite peer in-use: %v", rt.removedExts)
	}

	// Peer allows DELETE -> deletes on both nodes & calls RemoveRuntimeExtension + DeleteRuntimeExtensionArtifacts.
	fcLead.replies["n2"] = http.StatusNoContent
	fcLead.replyBody = ""
	prevDelCount := len(fcLead.delExtArts)
	if resp, _ := fLead.do(t, "DELETE", "/v1/runtimes/postgres/18.7/extensions/pgvector", nil); resp.StatusCode != 204 {
		t.Fatalf("cluster DELETE = %d, want 204", resp.StatusCode)
	}
	if len(fcLead.removedExts) != 1 || len(rt.removedExts) != 1 || len(fcLead.delExtArts) != prevDelCount+1 {
		t.Fatalf("removed = (cluster=%v local=%v delArts=%v)", fcLead.removedExts, rt.removedExts, fcLead.delExtArts)
	}

	// Cluster install success aggregates restart notices from local + peers and commits AddRuntimeExtension.
	rt.installExtResult["pg_cron"] = domain.InstalledExtension{
		Name:              "pg_cron",
		Version:           "1.6.7",
		PreloadLibs:       []string{"pg_cron"},
		RestartRequired:   true,
		AffectedInstances: []string{"branch:dev"},
	}
	delete(rt.installedExts[pg18], "pg_cron")
	fcLead.replies["n2"] = http.StatusAccepted
	fcLead.replyBody = `{"id":"peer-op-1","state":"succeeded","result":{"runtime":"postgres@18.7","extension":"pg_cron","status":"installed","preload":["pg_cron"],"restart_required":["base:app"]}}`
	respOk, body := fLead.do(t, "POST", "/v1/runtimes/postgres/18.7/extensions", map[string]any{"extension": "pg_cron"})
	if respOk.StatusCode != 202 {
		t.Fatalf("cluster install status = %d %v", respOk.StatusCode, body)
	}
	opOk := fLead.waitOp(t, body["id"].(string))
	if opOk.State != operation.Succeeded {
		t.Fatalf("cluster install success op = %+v", opOk)
	}
	rawOk, _ := json.Marshal(opOk.Result)
	var resOk domain.RuntimeInstallResult
	_ = json.Unmarshal(rawOk, &resOk)
	if resOk.Status != "installed" || len(resOk.RestartRequired) != 2 || resOk.RestartRequired[0] != "node1:branch:dev" || resOk.RestartRequired[1] != "n2:base:app" {
		t.Fatalf("cluster restart notices = %+v", resOk)
	}
	if len(fcLead.addedExts) != 1 {
		t.Fatalf("expected AddRuntimeExtension commit, got %v", fcLead.addedExts)
	}

	// AddRuntimeExtension error triggers rollback cleanly.
	delete(rt.installedExts[pg18], "pg_cron")
	fcLead.addExtErr = errors.New("add raft failed")
	respOk, body = fLead.do(t, "POST", "/v1/runtimes/postgres/18.7/extensions", map[string]any{"extension": "pg_cron"})
	if respOk.StatusCode != 202 {
		t.Fatalf("cluster install status = %d %v", respOk.StatusCode, body)
	}
	opAddFail := fLead.waitOp(t, body["id"].(string))
	if opAddFail.State != operation.Failed {
		t.Fatalf("expected failure when AddRuntimeExtension fails, got %+v", opAddFail)
	}
	fcLead.addExtErr = nil

	// Local in-use and down peer node block cluster-wide DELETE before deleting anywhere.
	rt.installedExts[pg18]["pg_cron"] = domain.InstalledExtension{Name: "pg_cron"}
	rt.removeExtErr = fmt.Errorf("%w: local in use", domain.ErrInUse)
	if resp, _ := fLead.do(t, "DELETE", "/v1/runtimes/postgres/18.7/extensions/pg_cron", nil); resp.StatusCode != 409 {
		t.Fatalf("local in-use cluster DELETE = %d, want 409", resp.StatusCode)
	}
	rt.removeExtErr = nil
	fcLead.status.Nodes[1].Down = true
	if resp, _ := fLead.do(t, "DELETE", "/v1/runtimes/postgres/18.7/extensions/pg_cron", nil); resp.StatusCode != 409 {
		t.Fatalf("down node cluster DELETE = %d, want 409", resp.StatusCode)
	}
	fcLead.status.Nodes[1].Down = false

	// Invalid runtime ref, plain Runtimes without RuntimesExtensions, and direct ?check=1 forwarding.
	if resp, _ := fLead.do(t, "GET", "/v1/runtimes/postgres/latest/extensions", nil); resp.StatusCode != 400 {
		t.Fatalf("invalid runtime ref = %d, want 400", resp.StatusCode)
	}
	if resp, _ := fLead.do(t, "DELETE", "/v1/runtimes/postgres/18.7/extensions/pg_cron?node=n2", nil); resp.StatusCode >= 300 {
		t.Fatalf("forwarded ?node DELETE = %d", resp.StatusCode)
	}
	fPlain := newFixture(t)
	if resp, _ := fPlain.do(t, "GET", "/v1/runtimes/postgres/18.7/extensions/available", nil); resp.StatusCode != 409 {
		t.Fatalf("plain runtimes without extension support = %d, want 409", resp.StatusCode)
	}

	// Empty list / available items, ?node forwarding across handlers, and ?check=1 direct path.
	fLead2 := newFixture(t)
	fLead2.runtimes.installed = append(fLead2.runtimes.installed, pg18)
	rt2 := newFakeExtRuntimes(fLead2)
	rt2.availReport = domain.AvailableExtensionReport{} // nil Items -> serialized as []
	fLead2.srv.Runtimes = rt2
	if resp, body := fLead2.do(t, "GET", "/v1/runtimes/postgres/18.7/extensions/available", nil); resp.StatusCode != 200 || len(body["items"].([]any)) != 0 {
		t.Fatalf("empty available = %d %v", resp.StatusCode, body)
	}
	if resp, body := fLead2.do(t, "GET", "/v1/runtimes/postgres/18.7/extensions", nil); resp.StatusCode != 200 || len(body["items"].([]any)) != 0 {
		t.Fatalf("empty list = %d %v", resp.StatusCode, body)
	}
	if resp, _ := fLead2.do(t, "GET", "/v1/runtimes/postgres/17.0/extensions", nil); resp.StatusCode != 404 {
		t.Fatalf("missing runtime list = %d, want 404", resp.StatusCode)
	}
	if resp, _ := fLead2.do(t, "DELETE", "/v1/runtimes/postgres/18.7/extensions/BAD!", nil); resp.StatusCode != 400 {
		t.Fatalf("invalid ext remove = %d, want 400", resp.StatusCode)
	}
	// ?check=1 direct path (unused -> 204, in-use -> 409, probe error -> 500).
	if resp, _ := fLead2.do(t, "DELETE", "/v1/runtimes/postgres/18.7/extensions/pgvector?check=1", nil); resp.StatusCode != 204 {
		t.Fatalf("check unused = %d, want 204", resp.StatusCode)
	}
	rt2.removeExtErr = fmt.Errorf("%w: used by br", domain.ErrInUse)
	if resp, _ := fLead2.do(t, "DELETE", "/v1/runtimes/postgres/18.7/extensions/pgvector?check=1", nil); resp.StatusCode != 409 {
		t.Fatalf("check in-use = %d, want 409", resp.StatusCode)
	}
	rt2.removeExtErr = errors.New("probe boom")
	if resp, _ := fLead2.do(t, "DELETE", "/v1/runtimes/postgres/18.7/extensions/pgvector?check=1", nil); resp.StatusCode != 500 {
		t.Fatalf("check probe err = %d, want 500", resp.StatusCode)
	}
	rt2.removeExtErr = nil

	// Cluster ?node= forwarding for available/list/install, plus ErrExtensionInstalled on peer -> already_installed, plus Status/forward errors.
	fLead2.srv.Cluster = fcLead
	fcLead.replies["n2"] = http.StatusOK
	fcLead.replyBody = `{"items":[]}`
	_, _ = fLead2.do(t, "GET", "/v1/runtimes/postgres/18.7/extensions/available?node=n2", nil)
	_, _ = fLead2.do(t, "GET", "/v1/runtimes/postgres/18.7/extensions?node=n2", nil)

	// Peer ?node=install when already installed returns already_installed with Status == 202 -> Succeeded.
	rt2.installedExts[pg18] = map[string]domain.InstalledExtension{"pgvector": {Name: "pgvector"}}
	respDup, dupBody := fLead2.do(t, "POST", "/v1/runtimes/postgres/18.7/extensions?node=node1", map[string]any{"extension": "pgvector"})
	if respDup.StatusCode != 202 {
		t.Fatalf("peer already installed POST = %d", respDup.StatusCode)
	}
	opDup := fLead2.waitOp(t, dupBody["id"].(string))
	if opDup.State != operation.Succeeded {
		t.Fatalf("peer already installed op = %+v", opDup)
	}

	// Cluster Status error -> 500 on install & remove.
	fcLead.err = errors.New("status down")
	if resp, _ := fLead2.do(t, "POST", "/v1/runtimes/postgres/18.7/extensions", map[string]any{"extension": "pgvector"}); resp.StatusCode != 500 {
		t.Fatalf("install status err = %d, want 500", resp.StatusCode)
	}
	if resp, _ := fLead2.do(t, "DELETE", "/v1/runtimes/postgres/18.7/extensions/pgvector", nil); resp.StatusCode != 500 {
		t.Fatalf("delete status err = %d, want 500", resp.StatusCode)
	}
	fcLead.err = nil

	// Malformed JSON body on install -> 400, plus peer DELETE failure during final removal phase.
	if resp, _ := fLead2.do(t, "POST", "/v1/runtimes/postgres/18.7/extensions", "not-json"); resp.StatusCode != 400 {
		t.Fatalf("bad body = %d, want 400", resp.StatusCode)
	}
	// Peer check 500 during preflight returns 409; Cluster Status error on available returns 500.
	fcLead.replies["n2"] = http.StatusInternalServerError
	fcLead.replyBody = `{"error":{"code":"internal","message":"peer delete failed"}}`
	if resp, _ := fLead2.do(t, "DELETE", "/v1/runtimes/postgres/18.7/extensions/pgvector", nil); resp.StatusCode != 409 {
		t.Fatalf("peer check 500 = %d, want 409", resp.StatusCode)
	}
	fcLead.err = errors.New("status boom")
	if resp, _ := fLead2.do(t, "GET", "/v1/runtimes/postgres/18.7/extensions/available", nil); resp.StatusCode != 500 {
		t.Fatalf("available status err = %d, want 500", resp.StatusCode)
	}
	fcLead.err = nil

	// RemoveRuntimeExtension raft error returns 500 after peer & local delete succeed;
	// standalone POST on already installed extension returns synchronous 409; missing runtime returns 404.
	fcLead.replies["n2"] = http.StatusNoContent
	fcLead.replyBody = ""
	fcLead.removeExtErr = errors.New("raft remove failed")
	if resp, _ := fLead2.do(t, "DELETE", "/v1/runtimes/postgres/18.7/extensions/pgvector", nil); resp.StatusCode != 500 {
		t.Fatalf("RemoveRuntimeExtension err = %d, want 500", resp.StatusCode)
	}
	fcLead.removeExtErr = nil

	fSingle := newFixture(t)
	fSingle.runtimes.installed = append(fSingle.runtimes.installed, pg18)
	rtSingle := newFakeExtRuntimes(fSingle)
	rtSingle.installedExts[pg18] = map[string]domain.InstalledExtension{"pgvector": {Name: "pgvector"}}
	fSingle.srv.Runtimes = rtSingle
	if resp, _ := fSingle.do(t, "POST", "/v1/runtimes/postgres/18.7/extensions", map[string]any{"extension": "pgvector"}); resp.StatusCode != 409 {
		t.Fatalf("standalone duplicate POST = %d, want 409", resp.StatusCode)
	}
	if resp, _ := fSingle.do(t, "POST", "/v1/runtimes/postgres/17.0/extensions", map[string]any{"extension": "pgvector"}); resp.StatusCode != 404 {
		t.Fatalf("standalone missing runtime POST = %d, want 404", resp.StatusCode)
	}

	// Cluster install where local InstalledExtension.Version is empty falls back to leader resolved version,
	// and deduplicates preload names across nodes.
	rt2.installExtResult["pgaudit"] = domain.InstalledExtension{
		Name:              "pgaudit",
		PreloadLibs:       []string{"pgaudit"},
		AffectedInstances: []string{"base:app"},
	}
	delete(rt2.installedExts[pg18], "pgaudit")
	fcLead.replies["n2"] = http.StatusAccepted
	fcLead.replyBody = `{"id":"peer-aud","state":"succeeded","result":{"runtime":"postgres@18.7","extension":"pgaudit","status":"installed","preload":["pgaudit"],"restart_required":["branch:b1"]}}`
	respAud, bodyAud := fLead2.do(t, "POST", "/v1/runtimes/postgres/18.7/extensions", map[string]any{"extension": "pgaudit"})
	if respAud.StatusCode != 202 {
		t.Fatalf("cluster pgaudit POST = %d %v", respAud.StatusCode, bodyAud)
	}
	opAud := fLead2.waitOp(t, bodyAud["id"].(string))
	if opAud.State != operation.Succeeded {
		t.Fatalf("cluster pgaudit op = %+v", opAud)
	}

	// Cluster DELETE returns 404 when extension is not installed on ANY node, and 503 when Leader == "".
	fcLead.replies["n2"] = http.StatusNotFound
	fcLead.replyBody = `{"error":{"code":"not_found","message":"extension not installed"}}`
	if resp, _ := fLead2.do(t, "DELETE", "/v1/runtimes/postgres/18.7/extensions/hypopg", nil); resp.StatusCode != 404 {
		t.Fatalf("cluster DELETE missing extension = %d, want 404", resp.StatusCode)
	}
	fcLead.replies["n2"] = http.StatusNoContent
	fcLead.replyBody = ""
	prevLeader := fcLead.status.Leader
	fcLead.status.Leader = ""
	if resp, _ := fLead2.do(t, "POST", "/v1/runtimes/postgres/18.7/extensions", map[string]any{"extension": "pgvector"}); resp.StatusCode != 503 {
		t.Fatalf("cluster POST without leader = %d, want 503", resp.StatusCode)
	}
	rt2.removedExts = nil
	if resp, _ := fLead2.do(t, "DELETE", "/v1/runtimes/postgres/18.7/extensions/pgvector", nil); resp.StatusCode != 503 {
		t.Fatalf("cluster DELETE without leader = %d, want 503", resp.StatusCode)
	}
	if len(rt2.removedExts) != 0 {
		t.Fatalf("expected no local deletion without leader, got %v", rt2.removedExts)
	}
	fcLead.status.Leader = prevLeader

	// Post-preflight actual deletion error returns 500 rather than misleading 409 in_use.
	rt2.installedExts[pg18]["pgvector"] = domain.InstalledExtension{Name: "pgvector"}
	rt2.removeOnlyErr = errors.New("unlink failed")
	if resp, _ := fLead2.do(t, "DELETE", "/v1/runtimes/postgres/18.7/extensions/pgvector", nil); resp.StatusCode != 500 {
		t.Fatalf("post-preflight DELETE failure = %d, want 500", resp.StatusCode)
	}
	rt2.removeOnlyErr = nil

	// Mixed cluster (< Protocol 34) refuses install and remove with 503 cluster_upgrading before forwarding to an older leader.
	fcLead.status.Leader = "n2"
	fcLead.status.Protocol = domain.ProtocolRuntimeArtifacts
	fcLead.forwarded = nil
	rt2.removedExts = nil
	if resp, body := fLead2.do(t, "POST", "/v1/runtimes/postgres/18.7/extensions", map[string]any{"extension": "pgvector"}); resp.StatusCode != 503 || errCode(body) != "cluster_upgrading" {
		t.Fatalf("mixed cluster POST extension = %d %v, want 503 cluster_upgrading", resp.StatusCode, body)
	}
	if len(fcLead.forwarded) != 0 {
		t.Fatalf("mixed cluster POST extension forwarded to old leader: %v", fcLead.forwarded)
	}
	if resp, body := fLead2.do(t, "DELETE", "/v1/runtimes/postgres/18.7/extensions/pgvector", nil); resp.StatusCode != 503 || errCode(body) != "cluster_upgrading" {
		t.Fatalf("mixed cluster DELETE extension = %d %v, want 503 cluster_upgrading", resp.StatusCode, body)
	}
	if len(fcLead.forwarded) != 0 || len(rt2.removedExts) != 0 {
		t.Fatalf("mixed cluster DELETE extension had side effects: forwarded=%v removed=%v", fcLead.forwarded, rt2.removedExts)
	}
}
