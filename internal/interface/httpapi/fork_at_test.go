package httpapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/interface/httpapi"
	"github.com/db-branch/db-branch/pkg/ext"
)

type stubHistoryForkHandler struct {
	caps      []string
	planOut   map[string]any
	statusErr error
	planErr   error
	planCode  int
	planRaw   string
	planErrJS string
	calls     []ext.Request
}

func (s *stubHistoryForkHandler) Serve(_ context.Context, r ext.Request) (ext.Response, error) {
	s.calls = append(s.calls, r)
	if r.Method == http.MethodGet && r.Path == "/status" {
		if s.statusErr != nil {
			return ext.Response{}, s.statusErr
		}
		b, _ := json.Marshal(map[string]any{"licensed": true, "capabilities": s.caps})
		return ext.Response{Status: 200, ContentType: "application/json", Body: b}, nil
	}
	if r.Method == http.MethodPost && strings.HasSuffix(r.Path, "/fork-plan") {
		if s.planErr != nil {
			return ext.Response{}, s.planErr
		}
		if s.planCode != 0 {
			return ext.Response{Status: s.planCode, ContentType: "application/json", Body: []byte(s.planErrJS)}, nil
		}
		if s.planRaw != "" {
			return ext.Response{Status: 200, ContentType: "application/json", Body: []byte(s.planRaw)}, nil
		}
		b, _ := json.Marshal(s.planOut)
		return ext.Response{Status: 200, ContentType: "application/json", Body: b}, nil
	}
	return ext.Response{Status: 404, ContentType: "application/json", Body: []byte(`{"error":{"code":"not_found","message":"nope"}}`)}, nil
}

func recordedParent() domain.Branch {
	return domain.Branch{
		Name: name("parent"), Base: name("prod"), Snapshot: "s1", Runtime: mysql84,
		Status: domain.BranchReady, Port: 40001, Node: "node1", User: "parent", Password: "pw",
		Owner: "sso:alice", OwnerName: "alice", Record: true, CreatedAt: t0,
	}
}

func TestForkBranch_AtとGTID指定でhistoryの計画に基づきフォークする(t *testing.T) {
	f := newFixture(t)
	f.branches.branches["parent"] = recordedParent()
	h := &stubHistoryForkHandler{
		caps: []string{"restore_dry_run", "fork_at"},
		planOut: map[string]any{
			"dry_run":   true,
			"line":      0,
			"base":      "c1",
			"base_gtid": "bcbb7a9f-de9f-11f1-b6b1-bc24113d770e:5",
			"replay":    2,
			"gtid":      "bcbb7a9f-de9f-11f1-b6b1-bc24113d770e:7",
			"time":      "2026-11-12T10:07:00Z",
			"sql":       "insert into d.t values (7)",
		},
	}
	f.srv.ExtHandlers = map[string]ext.Handler{"history": h}

	// Dry-run without name returns 200 preview without invoking ForkBranch.
	resp, body := f.do(t, "POST", "/v1/branches/parent/fork", map[string]any{
		"at": "2026-11-12T10:07:30Z", "dry_run": true,
	})
	if resp.StatusCode != 200 || body["base"] != "c1" || body["replay"] != float64(2) || body["gtid"] != "bcbb7a9f-de9f-11f1-b6b1-bc24113d770e:7" {
		t.Fatalf("dry-run = %d %v", resp.StatusCode, body)
	}
	if len(f.branches.calls) != 0 {
		t.Fatalf("dry-run must not call ForkBranch: %v", f.branches.calls)
	}

	// Actual GTID + before fork calls ForkBranch with Checkpoint=c1, CleanupOnFail=true, ReplayNote.
	resp, body = f.do(t, "POST", "/v1/branches/parent/fork", map[string]any{
		"name": "child", "gtid": "bcbb7a9f-de9f-11f1-b6b1-bc24113d770e:8", "before": true, "line": 0, "ttl": "4h",
	})
	if resp.StatusCode != 202 || body["kind"] != "branch.fork" {
		t.Fatalf("fork gtid = %d %v", resp.StatusCode, body)
	}
	if op := f.waitOp(t, body["id"].(string)); op.State != "succeeded" {
		t.Fatalf("op = %+v", op)
	}
	got := f.branches.lastFork
	if got.Checkpoint != "c1" || got.Clean || !got.CleanupOnFail || got.TTL != 4*time.Hour {
		t.Errorf("lastFork = %+v", got)
	}
	if !strings.Contains(got.ReplayNote, `"source_branch":"parent"`) || !strings.Contains(got.ReplayNote, `"upto":"bcbb7a9f-de9f-11f1-b6b1-bc24113d770e:7"`) {
		t.Errorf("ReplayNote = %q", got.ReplayNote)
	}

	// Zero-replay plan sets Checkpoint=c1 and leaves ReplayNote empty.
	h.planOut["replay"] = 0
	resp, body = f.do(t, "POST", "/v1/branches/parent/fork", map[string]any{
		"name": "child-zero", "gtid": "bcbb7a9f-de9f-11f1-b6b1-bc24113d770e:5",
	})
	if resp.StatusCode != 202 {
		t.Fatalf("fork zero replay = %d %v", resp.StatusCode, body)
	}
	f.waitOp(t, body["id"].(string))
	if f.branches.lastFork.ReplayNote != "" || f.branches.lastFork.Checkpoint != "c1" || !f.branches.lastFork.CleanupOnFail {
		t.Errorf("zero replay lastFork = %+v", f.branches.lastFork)
	}
}

func TestForkBranch_AtとGTIDの入力バリデーションと非対応エンジンと権限(t *testing.T) {
	f := newFixture(t)
	f.srv.TokenAuth = &multiTokens{principals: map[string]ext.Principal{
		"t-alice": {ID: "sso:alice", Name: "alice", Roles: []string{"scope:branches"}},
		"t-bob":   {ID: "sso:bob", Name: "bob", Roles: []string{"scope:branches"}},
	}}
	f.branches.branches["parent"] = recordedParent()
	f.branches.branches["plain"] = domain.Branch{
		Name: name("plain"), Base: name("prod"), Snapshot: "s1", Runtime: mysql84,
		Status: domain.BranchReady, Port: 40002, Node: "node1", Owner: "sso:alice", OwnerName: "alice", Record: false, CreatedAt: t0,
	}
	f.branches.branches["pg"] = domain.Branch{
		Name: name("pg"), Base: name("pgprod"), Snapshot: "s1", Runtime: pg18,
		Status: domain.BranchReady, Port: 40003, Node: "node1", Owner: "sso:alice", OwnerName: "alice", Record: true, CreatedAt: t0,
	}
	mdb, _ := domain.ParseRuntimeRef("mariadb@11.4.4")
	f.branches.branches["mdb"] = domain.Branch{
		Name: name("mdb"), Base: name("mdbprod"), Snapshot: "s1", Runtime: mdb,
		Status: domain.BranchReady, Port: 40004, Node: "node1", Owner: "sso:alice", OwnerName: "alice", Record: true, CreatedAt: t0,
	}
	my57, _ := domain.ParseRuntimeRef("mysql@5.7.44")
	f.branches.branches["my57"] = domain.Branch{
		Name: name("my57"), Base: name("prod"), Snapshot: "s1", Runtime: my57,
		Status: domain.BranchReady, Port: 40005, Node: "node1", Owner: "sso:alice", OwnerName: "alice", Record: true, CreatedAt: t0,
	}

	h := &stubHistoryForkHandler{caps: []string{"restore_dry_run", "fork_at"}, planOut: map[string]any{"line": 0, "base": "c1", "replay": 0, "gtid": "u:1"}}
	f.srv.ExtHandlers = map[string]ext.Handler{"history": h}
	srv := f.srv.Handler(false)

	// Invalid request combinations -> 400.
	for _, body := range []map[string]any{
		{"name": "c", "at": "2026-11-12T10:00:00Z", "gtid": "u:1"},
		{"name": "c", "checkpoint": "cp1", "at": "2026-11-12T10:00:00Z"},
		{"name": "c", "checkpoint": "cp1", "gtid": "u:1"},
		{"name": "c", "before": true},
		{"name": "c", "at": "2026-11-12T10:00:00Z", "before": true},
		{"name": "c", "line": 0},
		{"name": "c", "dry_run": true},
		{"name": "c", "at": "not-a-time"},
		{"name": "c", "at": "2026-11-12T10:00:00Z", "line": -1},
	} {
		if resp, b := send(t, srv, "POST", "/v1/branches/parent/fork", body, as("t-alice")); resp.StatusCode != 400 {
			t.Errorf("body %v = %d %v, want 400", body, resp.StatusCode, b)
		}
	}

	// Non-MySQL and MySQL < 8.0 -> 409 feature_not_supported with clear message.
	for _, tc := range []struct{ br, want string }{{"pg", "postgres"}, {"mdb", "mariadb"}, {"my57", "5.7.44"}} {
		resp, b := send(t, srv, "POST", "/v1/branches/"+tc.br+"/fork", map[string]any{"name": "c", "at": "2026-11-12T10:00:00Z"}, as("t-alice"))
		if resp.StatusCode != 409 || !strings.Contains(fmt.Sprint(b), tc.want) {
			t.Errorf("%s = %d %v, want 409 mentioning %q", tc.br, resp.StatusCode, b, tc.want)
		}
	}

	// Unrecorded -> 409.
	if resp, b := send(t, srv, "POST", "/v1/branches/plain/fork", map[string]any{"name": "c", "at": "2026-11-12T10:00:00Z"}, as("t-alice")); resp.StatusCode != 409 || !strings.Contains(fmt.Sprint(b), "not recorded") {
		t.Errorf("plain = %d %v", resp.StatusCode, b)
	}

	// branches-scoped owner token succeeds, another user gets 403, ext.history.read denial gets 403.
	if resp, b := send(t, srv, "POST", "/v1/branches/parent/fork", map[string]any{"at": "2026-11-12T10:00:00Z", "dry_run": true}, as("t-alice")); resp.StatusCode != 200 {
		t.Errorf("t-alice dry-run = %d %v", resp.StatusCode, b)
	}
	if resp, _ := send(t, srv, "POST", "/v1/branches/parent/fork", map[string]any{"at": "2026-11-12T10:00:00Z", "dry_run": true}, as("t-bob")); resp.StatusCode != 403 {
		t.Errorf("t-bob dry-run = %d, want 403", resp.StatusCode)
	}
	// Open parent branch still rejects anonymous callers and other users on dry-run fork-at.
	f.branches.branches["open-parent"] = domain.Branch{
		Name: name("open-parent"), Base: name("prod"), Snapshot: "s1", Runtime: mysql84,
		Status: domain.BranchReady, Port: 40006, Node: "node1", Owner: "sso:alice", OwnerName: "alice", Access: "open", Record: true, CreatedAt: t0,
	}
	if resp, _ := send(t, srv, "POST", "/v1/branches/open-parent/fork", map[string]any{"at": "2026-11-12T10:00:00Z", "dry_run": true}, nil); resp.StatusCode != 401 && resp.StatusCode != 403 {
		t.Errorf("anon open-parent dry-run = %d, want 401/403", resp.StatusCode)
	}
	if resp, _ := send(t, srv, "POST", "/v1/branches/open-parent/fork", map[string]any{"at": "2026-11-12T10:00:00Z", "dry_run": true}, as("t-bob")); resp.StatusCode != 403 {
		t.Errorf("other-user open-parent dry-run = %d, want 403", resp.StatusCode)
	}
	f.srv.Ext.Authorizer = ext.Authorizer(denyHistoryReadAuthz{})
	if resp, _ := send(t, srv, "POST", "/v1/branches/parent/fork", map[string]any{"at": "2026-11-12T10:00:00Z", "dry_run": true}, as("t-alice")); resp.StatusCode != 403 {
		t.Errorf("deny ext.history.read = %d, want 403", resp.StatusCode)
	}
	f.srv.Ext.Authorizer = nil

	// Old history module without fork_at capability, missing history module, and module error forwarding.
	h.caps = []string{"restore_dry_run"}
	if resp, b := send(t, srv, "POST", "/v1/branches/parent/fork", map[string]any{"at": "2026-11-12T10:00:00Z", "dry_run": true}, as("t-alice")); resp.StatusCode != 409 || !strings.Contains(fmt.Sprint(b), "update the history module") {
		t.Errorf("old history = %d %v", resp.StatusCode, b)
	}
	h.caps = []string{"restore_dry_run", "fork_at"}
	h.planCode = 409
	h.planErrJS = `{"error":{"code":"conflict","message":"gtid not found"}}`
	if resp, b := send(t, srv, "POST", "/v1/branches/parent/fork", map[string]any{"name": "c", "gtid": "u:999"}, as("t-alice")); resp.StatusCode != 409 || !strings.Contains(fmt.Sprint(b), "gtid not found") {
		t.Errorf("module 409 = %d %v", resp.StatusCode, b)
	}
	h.planCode = 0
	h.planErr = errors.New("rpc down")
	if resp, _ := send(t, srv, "POST", "/v1/branches/parent/fork", map[string]any{"name": "c", "gtid": "u:1"}, as("t-alice")); resp.StatusCode != 500 {
		t.Errorf("module rpc error = %d, want 500", resp.StatusCode)
	}
	h.planErr = nil
	h.planRaw = "{not-json"
	if resp, _ := send(t, srv, "POST", "/v1/branches/parent/fork", map[string]any{"name": "c", "gtid": "u:1"}, as("t-alice")); resp.StatusCode != 500 {
		t.Errorf("module bad json = %d, want 500", resp.StatusCode)
	}
	h.planRaw = `{"line":0,"base":"","replay":0,"gtid":"u:1"}`
	if resp, _ := send(t, srv, "POST", "/v1/branches/parent/fork", map[string]any{"name": "c", "gtid": "u:1"}, as("t-alice")); resp.StatusCode != 500 {
		t.Errorf("module empty base = %d, want 500", resp.StatusCode)
	}
	h.planRaw = ""
	h.statusErr = errors.New("status rpc down")
	if resp, _ := send(t, srv, "POST", "/v1/branches/parent/fork", map[string]any{"name": "c", "gtid": "u:1"}, as("t-alice")); resp.StatusCode != 500 {
		t.Errorf("status rpc error = %d, want 500", resp.StatusCode)
	}
	h.statusErr = nil
	f.srv.ExtHandlers = nil
	if resp, b := send(t, srv, "POST", "/v1/branches/parent/fork", map[string]any{"name": "c", "at": "2026-11-12T10:00:00Z"}, as("t-alice")); resp.StatusCode != 409 || !strings.Contains(fmt.Sprint(b), "history module") {
		t.Errorf("no history module = %d %v", resp.StatusCode, b)
	}
}

type denyHistoryReadAuthz struct{}

func (denyHistoryReadAuthz) Authorize(_ context.Context, _ ext.Principal, action string, _ ext.Resource) error {
	if action == "ext.history.read" {
		return ext.ErrForbidden
	}
	return nil
}

func TestForkBranch_Atのリモート親転送とRecord検証(t *testing.T) {
	f := newFixture(t)
	f.branches.branches["remote"] = domain.Branch{
		Name: name("remote"), Base: name("prod"), Snapshot: "s1", Runtime: mysql84,
		Status: domain.BranchReady, Port: 40001, Node: "node2", Owner: "admin", OwnerName: "admin", Record: true, CreatedAt: t0,
	}
	var forwardedBodies []string
	f.srv.Cluster = &forkForwardCluster{
		fakeCluster: &fakeCluster{status: httpapi.ClusterStatus{Protocol: domain.ProtocolBranchFork}},
		onForward: func(node string) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				forwardedBodies = append(forwardedBodies, node+":"+string(b))
				w.Header().Set("Content-Type", "application/json")
				if strings.Contains(string(b), `"dry_run":true`) {
					w.WriteHeader(200)
					_, _ = w.Write([]byte(`{"dry_run":true,"line":0,"base":"c1","replay":1,"gtid":"u:2"}`))
					return
				}
				w.WriteHeader(202)
				_, _ = w.Write([]byte(`{"id":"op_rem","kind":"branch.fork","state":"running"}`))
			})
		},
	}
	f.srv.Ext.ServerOptioner = &captureRecordOptioner{}

	// Remote dry-run forwards to node2 without needing child name.
	resp, body := f.do(t, "POST", "/v1/branches/remote/fork", map[string]any{"at": "2026-11-12T10:00:00Z", "dry_run": true})
	if resp.StatusCode != 200 || body["base"] != "c1" {
		t.Fatalf("remote dry-run = %d %v", resp.StatusCode, body)
	}
	// Remote fork with record forwards to node2.
	resp, body = f.do(t, "POST", "/v1/branches/remote/fork", map[string]any{"name": "c-rem", "at": "2026-11-12T10:00:00Z", "record": true})
	if resp.StatusCode != 202 || len(forwardedBodies) != 2 {
		t.Fatalf("remote fork = %d %v forwarded=%v", resp.StatusCode, body, forwardedBodies)
	}

	// Remote non-admin owner prefix is applied before forwarding to node2.
	f.srv.TokenAuth = &multiTokens{principals: map[string]ext.Principal{
		"t-alice": {ID: "sso:alice", Name: "alice", Roles: []string{"scope:branches"}},
	}}
	f.branches.branches["alice-remote"] = domain.Branch{
		Name: name("alice-remote"), Base: name("prod"), Snapshot: "s1", Runtime: mysql84,
		Status: domain.BranchReady, Port: 40007, Node: "node2", Owner: "sso:alice", OwnerName: "alice", Record: true, CreatedAt: t0,
	}
	resp, _ = send(t, f.srv.Handler(false), "POST", "/v1/branches/alice-remote/fork", map[string]any{"name": "exp", "at": "2026-11-12T10:00:00Z"}, as("t-alice"))
	if resp.StatusCode != 202 || len(forwardedBodies) < 3 || !strings.Contains(forwardedBodies[2], `"owner":"sso:alice"`) {
		t.Fatalf("remote non-admin fork = %d forwarded=%v", resp.StatusCode, forwardedBodies)
	}
	f.srv.TokenAuth = nil

	// Local fork-at with record=true checks checkpoint runtime.
	f.branches.branches["local"] = recordedParent()
	f.branches.cps = []domain.Checkpoint{{Name: "c1", Runtime: mysql84.String()}}
	opt := &captureRecordOptioner{}
	f.srv.Ext.ServerOptioner = opt
	f.srv.ExtHandlers = map[string]ext.Handler{"history": &stubHistoryForkHandler{
		caps:    []string{"restore_dry_run", "fork_at"},
		planOut: map[string]any{"line": 0, "base": "c1", "replay": 0, "gtid": "u:5"},
	}}
	resp, body = f.do(t, "POST", "/v1/branches/local/fork", map[string]any{"name": "c-rec", "gtid": "u:5", "record": true})
	if resp.StatusCode != 202 || opt.last.Version != "8.4.13" {
		t.Fatalf("local record fork-at = %d %v opt=%+v", resp.StatusCode, body, opt.last)
	}
	f.waitOp(t, body["id"].(string))
}

func TestMCP_ForkBranchはAtとGTID指定をAPIへ渡す(t *testing.T) {
	httpapi.MCPPoll = time.Millisecond
	f := newFixture(t)
	f.srv.TokenAuth = &fakeTokens{}
	f.branches.branches["parent"] = domain.Branch{
		Name: name("parent"), Base: name("prod"), Snapshot: "s1", Runtime: mysql84,
		Status: domain.BranchReady, Port: 40001, Node: "node1", User: "parent", Password: "pw",
		Owner: "token:dev", OwnerName: "dev", Record: true, CreatedAt: t0,
	}
	f.srv.ExtHandlers = map[string]ext.Handler{"history": &stubHistoryForkHandler{
		caps: []string{"restore_dry_run", "fork_at"},
		planOut: map[string]any{
			"dry_run": true, "line": 0, "base": "c1", "base_gtid": "u:5", "replay": 2, "gtid": "u:7",
		},
	}}
	s, err := mcpSession(t, f, "t-branches")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	out, isErr := callText(t, s, "fork_branch", map[string]any{
		"source": "parent", "name": "child-mcp", "gtid": "u:8", "before": true, "line": 0, "ttl": "2h",
	})
	if isErr || !strings.Contains(out, "child-mcp") {
		t.Fatalf("fork_branch MCP: isErr=%v out=%s", isErr, out)
	}
	got := f.branches.lastFork
	if got.Checkpoint != "c1" || !got.CleanupOnFail || !strings.Contains(got.ReplayNote, `"upto":"u:7"`) {
		t.Errorf("lastFork = %+v", got)
	}

	out2, isErr2 := callText(t, s, "fork_branch", map[string]any{
		"source": "parent", "name": "child-mcp-at", "at": "2026-11-12T10:07:30Z",
	})
	if isErr2 || !strings.Contains(out2, "child-mcp-at") {
		t.Fatalf("fork_branch at MCP: isErr=%v out=%s", isErr2, out2)
	}
}
