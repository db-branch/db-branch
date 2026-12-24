package httpapi_test

import (
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/interface/httpapi"
	"github.com/db-branch/db-branch/internal/usecase/tunnel"
	"github.com/db-branch/db-branch/pkg/ext"
)

func TestAutoPause_ブランチとベースのidle_pause設定と状態フィールドがAPIで扱える(t *testing.T) {
	f := newFixture(t)
	ts := t0.Add(15 * time.Minute)
	twoH := 2 * time.Hour
	f.branches.bases["prod"] = domain.Base{Name: name("prod"), Runtime: mysql84, Status: domain.BaseReady, IdlePause: &twoH}
	f.branches.branches["x"] = domain.Branch{
		Name: name("x"), Base: name("prod"), Runtime: mysql84, Status: domain.BranchPaused,
		IdlePause: &twoH, PausedReason: domain.PausedReasonIdle, LastConnectedAt: &ts, CreatedAt: t0,
	}

	_, got := f.do(t, "GET", "/v1/branches/x", nil)
	if got["paused_reason"] != "idle" || got["idle_pause"] != "2h0m0s" || got["last_connected_at"] != "2026-11-09T12:15:00Z" {
		t.Fatalf("branch JSON = %v", got)
	}
	_, gotBase := f.do(t, "GET", "/v1/bases/prod", nil)
	if gotBase["idle_pause"] != "2h0m0s" {
		t.Fatalf("base JSON = %v", gotBase)
	}

	// PATCH base idle_pause ("off", duration, null).
	if resp, body := f.do(t, "PATCH", "/v1/bases/prod", map[string]any{"idle_pause": "off"}); resp.StatusCode != 200 || body["idle_pause"] != "off" {
		t.Fatalf("PATCH base off = %d %v", resp.StatusCode, body)
	}
	if resp, body := f.do(t, "PATCH", "/v1/bases/prod", map[string]any{"idle_pause": nil}); resp.StatusCode != 200 || body["idle_pause"] != nil {
		t.Fatalf("PATCH base null = %d %v", resp.StatusCode, body)
	}
	if resp, _ := f.do(t, "PATCH", "/v1/bases/prod", map[string]any{"idle_pause": "-1m"}); resp.StatusCode != 400 {
		t.Fatalf("PATCH base invalid = %d, want 400", resp.StatusCode)
	}

	// PATCH branch idle_pause & create/fork idle_pause.
	if resp, body := f.do(t, "PATCH", "/v1/branches/x", map[string]any{"idle_pause": "45m"}); resp.StatusCode != 200 || body["idle_pause"] != "45m0s" {
		t.Fatalf("PATCH branch idle_pause = %d %v", resp.StatusCode, body)
	}
	if resp, body := f.do(t, "PATCH", "/v1/branches/x", map[string]any{"idle_pause": "off"}); resp.StatusCode != 200 || body["idle_pause"] != "off" {
		t.Fatalf("PATCH branch off = %d %v", resp.StatusCode, body)
	}
	if resp, body := f.do(t, "PATCH", "/v1/branches/x", map[string]any{"idle_pause": nil}); resp.StatusCode != 200 || body["idle_pause"] != nil {
		t.Fatalf("PATCH branch nil = %d %v", resp.StatusCode, body)
	}
	if resp, body := f.do(t, "POST", "/v1/branches", map[string]any{"name": "ap1", "base": "prod", "idle_pause": "15m"}); resp.StatusCode != 202 {
		t.Fatalf("create with idle_pause = %d", resp.StatusCode)
	} else {
		f.waitOp(t, body["id"].(string))
	}
	if f.branches.lastCreate.IdlePause == nil || *f.branches.lastCreate.IdlePause != 15*time.Minute {
		t.Fatalf("lastCreate.IdlePause = %v", f.branches.lastCreate.IdlePause)
	}
	if resp, body := f.do(t, "POST", "/v1/branches/x/fork", map[string]any{"name": "ap2", "idle_pause": "off"}); resp.StatusCode != 202 {
		t.Fatalf("fork with idle_pause = %d", resp.StatusCode)
	} else {
		f.waitOp(t, body["id"].(string))
	}
	if f.branches.lastFork.IdlePause == nil || *f.branches.lastFork.IdlePause != 0 {
		t.Fatalf("lastFork.IdlePause = %v", f.branches.lastFork.IdlePause)
	}
}

func TestWake_トンネルとDSNとBranch取得とQueryとMCPで一時停止ブランチを起こし監査を記録する(t *testing.T) {
	f := newFixture(t)
	f.branches.resumeToReady = true
	sink := &recordingSink{}
	f.srv.Ext = ext.Module{AuditSink: sink}
	f.srv.TokenAuth = &fakeTokens{}
	f.srv.Modules = []string{"tunnel 0.7.0"}
	f.srv.Tunnels = tunnel.NewManager(tunnel.Config{Enabled: true})
	f.srv.Providers = providersOf(&fakeQuery{})
	f.srv.WakePoll = 5 * time.Millisecond

	seedPaused := func(nameStr, reason string) {
		f.branches.mu.Lock()
		f.branches.branches[nameStr] = domain.Branch{
			Name: name(nameStr), Base: name("prod"), Runtime: mysql84,
			Status: domain.BranchPaused, PausedReason: reason, Port: 40001, User: nameStr, Password: "pw",
			Owner: "token:dev", CreatedAt: t0,
		}
		f.branches.mu.Unlock()
	}

	// 1. POST /tunnels?wake=true wakes idle-paused branch and records branch.auto_resume.
	seedPaused("b-tun", domain.PausedReasonIdle)
	resp, body := send(t, f.srv.Handler(false), "POST", "/v1/branches/b-tun/tunnels?wake=true", nil, bearer("t-branches"))
	if resp.StatusCode != 201 || body["tunnel_id"] == "" {
		t.Fatalf("wake tunnel = %d %v", resp.StatusCode, body)
	}
	if !strings.Contains(strings.Join(sink.actions(), " "), "branch.auto_resume:token:dev:branch/b-tun:ok") {
		t.Errorf("audit missing branch.auto_resume: %v", sink.actions())
	}
	sink.reset()

	// 2. GET /dsn?wake=true wakes paused branch and returns DSN.
	seedPaused("b-dsn", domain.PausedReasonIdle)
	resp, body = send(t, f.srv.Handler(false), "GET", "/v1/branches/b-dsn/dsn?wake=true", nil, bearer("t-branches"))
	if resp.StatusCode != 200 || !strings.HasPrefix(body["dsn"].(string), "mysql://") {
		t.Fatalf("wake dsn = %d %v", resp.StatusCode, body)
	}
	if !strings.Contains(strings.Join(sink.actions(), " "), "branch.auto_resume:token:dev:branch/b-dsn:ok") {
		t.Errorf("audit missing branch.auto_resume on dsn: %v", sink.actions())
	}

	// 3. GET /branches/{name}?wake=true wakes paused branch.
	seedPaused("b-get", domain.PausedReasonIdle)
	resp, body = send(t, f.srv.Handler(false), "GET", "/v1/branches/b-get?wake=true", nil, bearer("t-branches"))
	if resp.StatusCode != 200 || body["status"] != "ready" {
		t.Fatalf("wake get = %d %v", resp.StatusCode, body)
	}

	// 4. POST /query with wake:true wakes paused branch and executes SQL.
	seedPaused("b-qry", domain.PausedReasonIdle)
	resp, body = send(t, f.srv.Handler(false), "POST", "/v1/branches/b-qry/query", map[string]any{"sql": "SELECT 1", "wake": true}, bearer("t-branches"))
	if resp.StatusCode != 200 {
		t.Fatalf("wake query = %d %v", resp.StatusCode, body)
	}

	// 5. MCP get_branch with wake:true wakes paused branch and returns ready + dsn.
	seedPaused("b-mcp", domain.PausedReasonIdle)
	s, err := mcpSession(t, f, "t-branches")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	out, isErr := callText(t, s, "get_branch", map[string]any{"branch": "b-mcp", "wake": true})
	if isErr || !strings.Contains(out, "mysql://") {
		t.Fatalf("mcp get_branch wake = isErr=%v %s", isErr, out)
	}

	// 6. Wake timeout returns 504 wake_timeout.
	f.branches.mu.Lock()
	f.branches.branches["b-hang"] = domain.Branch{
		Name: name("b-hang"), Base: name("prod"), Runtime: mysql84,
		Status: domain.BranchResuming, Owner: "token:dev", CreatedAt: t0,
	}
	f.branches.mu.Unlock()
	resp, body = send(t, f.srv.Handler(false), "GET", "/v1/branches/b-hang/dsn?wake=true&wake_timeout=20ms", nil, bearer("t-branches"))
	if resp.StatusCode != 504 || errCode(body) != "wake_timeout" {
		t.Fatalf("wake timeout = %d %v, want 504 wake_timeout", resp.StatusCode, body)
	}

	// 7. POST /reset?wake=true, MCP query wake, OnBranchReady/Activity hooks, and validation errors.
	var readyCalls, actCalls int
	f.srv.OnBranchReady = func(domain.Name) { readyCalls++ }
	f.srv.OnBranchActivity = func(domain.Name) { actCalls++ }

	seedPaused("b-rst", domain.PausedReasonIdle)
	resp, body = send(t, f.srv.Handler(false), "POST", "/v1/branches/b-rst/reset?wake=true", nil, bearer("t-branches"))
	if resp.StatusCode != 202 {
		t.Fatalf("reset wake = %d %v", resp.StatusCode, body)
	}
	f.waitOp(t, body["id"].(string))

	seedPaused("b-mq", domain.PausedReasonIdle)
	out, isErr = callText(t, s, "query", map[string]any{"branch": "b-mq", "sql": "SELECT 1", "wake": true})
	if isErr || !strings.Contains(out, "42") {
		t.Fatalf("mcp query wake = isErr=%v %s", isErr, out)
	}
	if readyCalls == 0 || actCalls == 0 {
		t.Errorf("expected OnBranchReady (%d) and OnBranchActivity (%d) hooks", readyCalls, actCalls)
	}

	out, isErr = callText(t, s, "create_branch", map[string]any{"name": "mcp-ap", "base": "prod", "idle_pause": "20m"})
	if isErr || f.branches.lastCreate.IdlePause == nil || *f.branches.lastCreate.IdlePause != 20*time.Minute {
		t.Fatalf("mcp create_branch idle_pause = isErr=%v %s %v", isErr, out, f.branches.lastCreate.IdlePause)
	}
	out, isErr = callText(t, s, "fork_branch", map[string]any{"source": "b-get", "name": "mcp-ap2", "idle_pause": "10m"})
	if isErr || f.branches.lastFork.IdlePause == nil || *f.branches.lastFork.IdlePause != 10*time.Minute {
		t.Fatalf("mcp fork_branch idle_pause = isErr=%v %s %v", isErr, out, f.branches.lastFork.IdlePause)
	}

	// Query param & JSON body edge errors.
	for _, tc := range []struct {
		method, path string
		body         any
		want         int
	}{
		{"GET", "/v1/branches/b-get?wake=notabool", nil, http.StatusBadRequest},
		{"GET", "/v1/branches/b-get?wake=true&wake_timeout=10m", nil, http.StatusBadRequest},
		{"POST", "/v1/branches/b-get/reset?wake=notabool", nil, http.StatusBadRequest},
		{"POST", "/v1/branches/b-get/tunnels?wake=notabool", nil, http.StatusBadRequest},
		{"POST", "/v1/branches/b-get/query", map[string]any{"sql": "SELECT 1", "wake": true, "wake_timeout": "0s"}, http.StatusBadRequest},
		{"PATCH", "/v1/branches/b-get", map[string]any{}, http.StatusBadRequest},
		{"PATCH", "/v1/branches/b-get", map[string]any{"idle_pause": 123}, http.StatusBadRequest},
		{"PATCH", "/v1/bases/prod", map[string]any{}, http.StatusBadRequest},
		{"PATCH", "/v1/bases/prod", map[string]any{"idle_pause": 123}, http.StatusBadRequest},
	} {
		r, b := f.do(t, tc.method, tc.path, tc.body)
		if r.StatusCode != tc.want {
			t.Errorf("%s %s = %d (%v), want %d", tc.method, tc.path, r.StatusCode, b, tc.want)
		}
	}

	// Conflict when branch is failed/resetting while wake=true, and default WakePoll fallback.
	f.srv.WakePoll = 0
	f.branches.mu.Lock()
	f.branches.branches["b-fail"] = domain.Branch{Name: name("b-fail"), Base: name("prod"), Runtime: mysql84, Status: domain.BranchFailed, Owner: "token:dev", CreatedAt: t0}
	f.branches.branches["b-pausing"] = domain.Branch{Name: name("b-pausing"), Base: name("prod"), Runtime: mysql84, Status: domain.BranchPausing, Owner: "token:dev", CreatedAt: t0}
	f.branches.mu.Unlock()
	if resp, _ = send(t, f.srv.Handler(false), "GET", "/v1/branches/b-fail?wake=true", nil, bearer("t-branches")); resp.StatusCode != 409 {
		t.Errorf("wake failed branch = %d, want 409", resp.StatusCode)
	}
	if resp, _ = send(t, f.srv.Handler(false), "POST", "/v1/branches/b-fail/reset?wake=true", nil, bearer("t-branches")); resp.StatusCode != 409 {
		t.Errorf("reset wake failed branch = %d, want 409", resp.StatusCode)
	}
	if resp, _ = send(t, f.srv.Handler(false), "POST", "/v1/branches/no-such-br/reset?wake=true", nil, bearer("t-branches")); resp.StatusCode != 404 {
		t.Errorf("reset missing branch = %d, want 404", resp.StatusCode)
	}
	go func() {
		time.Sleep(15 * time.Millisecond)
		f.branches.mu.Lock()
		b := f.branches.branches["b-pausing"]
		b.Status = domain.BranchPaused
		b.PausedReason = domain.PausedReasonIdle
		f.branches.branches["b-pausing"] = b
		f.branches.mu.Unlock()
	}()
	f.srv.WakePoll = 5 * time.Millisecond
	if resp, body = send(t, f.srv.Handler(false), "GET", "/v1/branches/b-pausing?wake=true", nil, bearer("t-branches")); resp.StatusCode != 200 || body["status"] != "ready" {
		t.Errorf("pausing->paused->ready wake = %d %v", resp.StatusCode, body)
	}

	// Create/fork invalid idle_pause -> 400; PATCH /bases idle_pause on mixed cluster -> 503.
	if resp, _ = f.do(t, "POST", "/v1/branches", map[string]any{"name": "bad-ap2", "base": "prod", "idle_pause": "bogus"}); resp.StatusCode != 400 {
		t.Errorf("create bad idle_pause = %d, want 400", resp.StatusCode)
	}
	if resp, _ = f.do(t, "POST", "/v1/branches/b-get/fork", map[string]any{"name": "bad-fk", "idle_pause": "bogus"}); resp.StatusCode != 400 {
		t.Errorf("fork bad idle_pause = %d, want 400", resp.StatusCode)
	}
	f.srv.Cluster = &fakeCluster{status: httpapi.ClusterStatus{Protocol: domain.ProtocolAutoPause - 1}}
	if resp, body = f.do(t, "PATCH", "/v1/bases/prod", map[string]any{"idle_pause": "1h"}); resp.StatusCode != 503 || errCode(body) != "cluster_upgrading" {
		t.Errorf("mixed protocol PATCH base idle_pause = %d %v, want 503 cluster_upgrading", resp.StatusCode, body)
	}
	// Mixed cluster refuses fork with idle_pause BEFORE forwarding to a remote parent node.
	fcFork := &fakeCluster{status: httpapi.ClusterStatus{Protocol: domain.ProtocolAutoPause - 1}}
	f.srv.Node = "n1"
	f.srv.Cluster = fcFork
	f.branches.mu.Lock()
	f.branches.branches["b-get-rem"] = domain.Branch{Name: name("b-get-rem"), Base: name("prod"), Node: "n2", Runtime: mysql84, Status: domain.BranchReady, Owner: "token:dev", CreatedAt: t0}
	f.branches.mu.Unlock()
	if resp, body = f.do(t, "POST", "/v1/branches/b-get-rem/fork", map[string]any{"name": "fk-mix", "idle_pause": "15m"}); resp.StatusCode != 503 || errCode(body) != "cluster_upgrading" || len(fcFork.forwarded) != 0 {
		t.Errorf("mixed protocol fork before forward = %d %v forwarded=%d", resp.StatusCode, body, len(fcFork.forwarded))
	}
	f.srv.Node = ""
	f.srv.Cluster = nil
}

func TestWake_再開失敗やFailClosed監査や他ノード転送と競合を正しく処理する(t *testing.T) {
	f := newFixture(t)
	f.branches.resumeToReady = true
	sink := &recordingSink{}
	f.srv.Ext = ext.Module{AuditSink: sink}
	f.srv.TokenAuth = &fakeTokens{}
	f.srv.Modules = []string{"tunnel 0.7.0", "audit 0.7.0"}
	f.srv.Tunnels = tunnel.NewManager(tunnel.Config{Enabled: true})
	f.srv.Providers = providersOf(&fakeQuery{})
	f.srv.WakePoll = 5 * time.Millisecond
	closed := true
	f.srv.AuditFailClosed = func() bool { return closed }

	seedPaused := func(n string) {
		f.branches.mu.Lock()
		f.branches.branches[n] = domain.Branch{
			Name: name(n), Base: name("prod"), Runtime: mysql84,
			Status: domain.BranchPaused, PausedReason: domain.PausedReasonIdle, Port: 40001, User: n, Password: "pw",
			Owner: "token:dev", CreatedAt: t0,
		}
		f.branches.mu.Unlock()
	}

	// Fail-closed audit attempt succeeds then wake succeeds.
	seedPaused("b-fc-ok")
	if resp, _ := send(t, f.srv.Handler(false), "GET", "/v1/branches/b-fc-ok?wake=true", nil, bearer("t-branches")); resp.StatusCode != 200 {
		t.Fatalf("fail-closed ok wake = %d", resp.StatusCode)
	}
	if !strings.Contains(strings.Join(sink.actions(), " "), "branch.auto_resume:token:dev:branch/b-fc-ok:attempt") {
		t.Errorf("missing attempt audit: %v", sink.actions())
	}

	// Fail-closed audit failure aborts resume before starting op.
	seedPaused("b-fc-err")
	sink.err = errors.New("audit down")
	if resp, _ := send(t, f.srv.Handler(false), "GET", "/v1/branches/b-fc-err?wake=true", nil, bearer("t-branches")); resp.StatusCode == 200 {
		t.Errorf("fail-closed err wake = %d, want error", resp.StatusCode)
	}
	sink.err = nil
	closed = false

	// Resume operation fails -> tunnel?wake=true / query wake / get?wake=true return conflict and audit tunnel denied.
	f.branches.fail = errors.New("mysqld crash")
	seedPaused("b-err")
	if resp, _ := send(t, f.srv.Handler(false), "POST", "/v1/branches/b-err/tunnels?wake=true", nil, bearer("t-branches")); resp.StatusCode != 409 {
		t.Errorf("tunnel wake fail = %d, want 409", resp.StatusCode)
	}
	if resp, _ := send(t, f.srv.Handler(false), "POST", "/v1/branches/b-err/query", map[string]any{"sql": "SELECT 1", "wake": true}, bearer("t-branches")); resp.StatusCode != 409 {
		t.Errorf("query wake fail = %d, want 409", resp.StatusCode)
	}
	f.branches.fail = nil

	// Concurrent in-flight resume (resuming -> paused with error) surfaces branch.Error on failure.
	f.branches.mu.Lock()
	f.branches.branches["b-conc"] = domain.Branch{
		Name: name("b-conc"), Base: name("prod"), Runtime: mysql84,
		Status: domain.BranchResuming, Owner: "token:dev", CreatedAt: t0,
	}
	f.branches.mu.Unlock()
	go func() {
		time.Sleep(15 * time.Millisecond)
		f.branches.mu.Lock()
		b := f.branches.branches["b-conc"]
		b.Status = domain.BranchPaused
		b.Error = "disk error"
		f.branches.branches["b-conc"] = b
		f.branches.mu.Unlock()
	}()
	if resp, _ := send(t, f.srv.Handler(false), "GET", "/v1/branches/b-conc?wake=true", nil, bearer("t-branches")); resp.StatusCode != 409 {
		t.Errorf("concurrent failing resume = %d, want 409", resp.StatusCode)
	}

	// Remote node forwarding for reset?wake=true, query wake:true, get?wake=true, dsn?wake=true, tunnels?wake=true.
	origWait := httpapi.ForwardWait
	httpapi.ForwardWait = 10 * time.Millisecond
	defer func() { httpapi.ForwardWait = origWait }()
	fc := &fakeCluster{
		status: httpapi.ClusterStatus{Mode: "cluster", Leader: "n1", Protocol: domain.ProtocolAutoPause, Nodes: []httpapi.NodeStatus{{Name: "n1"}, {Name: "n2"}}},
	}
	f.srv.Node = "n1"
	f.srv.Cluster = fc
	f.branches.mu.Lock()
	f.branches.branches["b-rem"] = domain.Branch{Name: name("b-rem"), Base: name("prod"), Node: "n2", Runtime: mysql84, Status: domain.BranchPaused, Owner: "token:dev", CreatedAt: t0}
	f.branches.mu.Unlock()
	for _, req := range []struct {
		method, path string
		body         any
	}{
		{"POST", "/v1/branches/b-rem/reset?wake=true", nil},
		{"POST", "/v1/branches/b-rem/query", map[string]any{"sql": "SELECT 1", "wake": true}},
		{"GET", "/v1/branches/b-rem?wake=true", nil},
		{"GET", "/v1/branches/b-rem/dsn?wake=true", nil},
		{"POST", "/v1/branches/b-rem/tunnels?wake=true", nil},
	} {
		before := len(fc.forwarded)
		_, _ = send(t, f.srv.Handler(false), req.method, req.path, req.body, bearer("t-branches"))
		if len(fc.forwarded) == before {
			t.Errorf("%s %s did not forward to remote node", req.method, req.path)
		}
	}

	// Security & atomicity checks:
	// 1) Anonymous caller and read-only viewer cannot wake paused branch via GET ?wake=true or /dsn?wake=true.
	f.srv.Cluster = nil
	f.srv.Node = ""
	f.branches.mu.Lock()
	f.branches.branches["b-open-paused"] = domain.Branch{
		Name: name("b-open-paused"), Base: name("prod"), Runtime: mysql84,
		Status: domain.BranchPaused, PausedReason: domain.PausedReasonIdle, Access: domain.AccessOpen,
		Owner: "token:dev", Port: 40001, User: "b", Password: "pw", CreatedAt: t0,
	}
	f.branches.mu.Unlock()
	if resp, _ := send(t, f.srv.Handler(false), "GET", "/v1/branches/b-open-paused?wake=true", nil, nil); resp.StatusCode != 401 && resp.StatusCode != 403 {
		t.Errorf("anonymous GET ?wake=true = %d, want 401/403", resp.StatusCode)
	}
	if b, _ := f.branches.get("b-open-paused"); b.Status != domain.BranchPaused {
		t.Errorf("anonymous wake mutated branch status to %s", b.Status)
	}
	f.srv.Ext.Authorizer = viewerReadsOnly{}
	if resp, _ := send(t, f.srv.Handler(true), "GET", "/v1/branches/b-open-paused?wake=true", nil, func(r *http.Request) {
		r.Header.Set("X-Db-Branch-Forwarded", "n9")
		r.Header.Set("X-Db-Branch-Principal", `{"id":"sso:bob","roles":["viewer"]}`)
	}); resp.StatusCode != 403 {
		t.Errorf("viewer GET ?wake=true = %d, want 403", resp.StatusCode)
	}
	f.srv.Ext.Authorizer = nil

	// 2) Seat limit blocks tunnel creation BEFORE waking a paused branch.
	f.branches.mu.Lock()
	f.branches.branches["b-over"] = domain.Branch{
		Name: name("b-over"), Base: name("prod"), Runtime: mysql84,
		Status: domain.BranchPaused, PausedReason: domain.PausedReasonIdle, Access: domain.AccessPrivate,
		Owner: "sso:over-limit", Port: 40001, User: "b", Password: "pw", CreatedAt: t0,
	}
	f.branches.mu.Unlock()
	f.srv.Seats = &failSeatAdmit{}
	if resp, body := send(t, f.srv.Handler(true), "POST", "/v1/branches/b-over/tunnels?wake=true", nil, func(r *http.Request) {
		r.Header.Set("X-Db-Branch-Forwarded", "n9")
		r.Header.Set("X-Db-Branch-Principal", `{"id":"sso:over-limit","roles":["developer"]}`)
	}); resp.StatusCode != 403 || errCode(body) != "seat_limit" {
		t.Errorf("seat_limit tunnel?wake=true = %d %v, want 403 seat_limit", resp.StatusCode, body)
	}
	if b, _ := f.branches.get("b-over"); b.Status != domain.BranchPaused {
		t.Errorf("seat_limit denied request still woke branch to %s", b.Status)
	}
	f.srv.Seats = nil

	// 3) patchBase / patchBranch validate all fields before persisting partial updates.
	f.branches.bases["prod"] = domain.Base{Name: name("prod"), Runtime: mysql84, Status: domain.BaseReady, Description: "orig"}
	if resp, _ := f.do(t, "PATCH", "/v1/bases/prod", map[string]any{"description": "changed", "idle_pause": "bogus"}); resp.StatusCode != 400 {
		t.Errorf("patchBase invalid = %d, want 400", resp.StatusCode)
	}
	if f.branches.bases["prod"].Description != "orig" {
		t.Errorf("patchBase persisted partial description: %q", f.branches.bases["prod"].Description)
	}
	origExp := t0.Add(time.Hour)
	f.branches.branches["b-atomic"] = domain.Branch{Name: name("b-atomic"), Base: name("prod"), Runtime: mysql84, Status: domain.BranchReady, ExpiresAt: &origExp, CreatedAt: t0}
	if resp, _ := f.do(t, "PATCH", "/v1/branches/b-atomic", map[string]any{"ttl": "10h", "idle_pause": "bogus"}); resp.StatusCode != 400 {
		t.Errorf("patchBranch invalid = %d, want 400", resp.StatusCode)
	}
	if !f.branches.branches["b-atomic"].ExpiresAt.Equal(origExp) {
		t.Errorf("patchBranch persisted partial TTL change")
	}

	// 4) fail-closed audit sink during wake returns 503 audit_unavailable; Cluster.Status error in createBranch propagates.
	f.branches.mu.Lock()
	f.branches.branches["b-audit-fc"] = domain.Branch{
		Name: name("b-audit-fc"), Base: name("prod"), Runtime: mysql84,
		Status: domain.BranchPaused, PausedReason: domain.PausedReasonIdle, Owner: "token:dev", CreatedAt: t0,
	}
	f.branches.mu.Unlock()
	prevSink := f.srv.Ext.AuditSink
	f.srv.Ext.AuditSink = failingAuditSink{err: errors.New("disk full")}
	f.srv.AuditFailClosed = func() bool { return true }
	if resp, body := send(t, f.srv.Handler(false), "GET", "/v1/branches/b-audit-fc?wake=true", nil, bearer("t-branches")); resp.StatusCode != 503 || errCode(body) != "audit_unavailable" {
		t.Errorf("fail-closed wake = %d %v, want 503 audit_unavailable", resp.StatusCode, body)
	}
	f.srv.Ext.AuditSink = prevSink
	f.srv.AuditFailClosed = nil

	f.srv.Cluster = &fakeCluster{err: errors.New("cluster down")}
	if resp, _ := f.do(t, "POST", "/v1/branches", map[string]any{"name": "ap-cl-err", "base": "prod", "idle_pause": "10m"}); resp.StatusCode != 500 {
		t.Errorf("createBranch with failing Cluster.Status = %d, want 500", resp.StatusCode)
	}
	f.srv.Cluster = nil
}

func TestWakePaths_失敗や転送時にはアクセス時刻と接続活動を記録せず成功時のみ記録する(t *testing.T) {
	f := newFixture(t)
	f.branches.resumeToReady = true
	f.srv.TokenAuth = &fakeTokens{}
	f.srv.Modules = []string{"tunnel 0.7.0"}
	f.srv.Tunnels = tunnel.NewManager(tunnel.Config{Enabled: true})
	q := &fakeQuery{}
	f.srv.Providers = providersOf(q)
	f.srv.WakePoll = 5 * time.Millisecond

	var mu sync.Mutex
	var accesses, activities, readies []string
	resetCounts := func() {
		mu.Lock()
		accesses, activities, readies = nil, nil, nil
		mu.Unlock()
	}
	counts := func() (a, act, rdy []string) {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), accesses...), append([]string(nil), activities...), append([]string(nil), readies...)
	}
	f.srv.TouchBranchAccess = func(name string) {
		mu.Lock()
		accesses = append(accesses, name)
		mu.Unlock()
	}
	f.srv.OnBranchActivity = func(n domain.Name) {
		mu.Lock()
		activities = append(activities, n.String())
		mu.Unlock()
	}
	f.srv.OnBranchReady = func(n domain.Name) {
		mu.Lock()
		readies = append(readies, n.String())
		mu.Unlock()
	}

	seed := func(nameStr string, status domain.BranchStatus, node string) {
		f.branches.mu.Lock()
		f.branches.branches[nameStr] = domain.Branch{
			Name: name(nameStr), Base: name("prod"), Node: node, Runtime: mysql84,
			Status: status, PausedReason: domain.PausedReasonIdle,
			Port: 40001, User: nameStr, Password: "pw", Owner: "token:dev", CreatedAt: t0,
		}
		f.branches.mu.Unlock()
	}

	// 1. getBranch: 読み取り専用メタデータ取得のため、成功時も wake=true 時も access/activity を記録しない（wake 時は ready のみ）。
	seed("b-get-ready", domain.BranchReady, "")
	seed("b-get-paused", domain.BranchPaused, "")
	if resp, _ := send(t, f.srv.Handler(false), "GET", "/v1/branches/b-get-ready", nil, bearer("t-branches")); resp.StatusCode != 200 {
		t.Fatalf("get ready = %d", resp.StatusCode)
	}
	a, act, rdy := counts()
	if len(a) != 0 || len(act) != 0 || len(rdy) != 0 {
		t.Fatalf("getBranch(ready) recorded access=%v activity=%v ready=%v", a, act, rdy)
	}
	if resp, _ := send(t, f.srv.Handler(false), "GET", "/v1/branches/b-get-paused?wake=true", nil, bearer("t-branches")); resp.StatusCode != 200 {
		t.Fatalf("get wake = %d", resp.StatusCode)
	}
	a, act, rdy = counts()
	if len(a) != 0 || len(act) != 0 || len(rdy) == 0 {
		t.Fatalf("getBranch(wake) access=%v activity=%v ready=%v", a, act, rdy)
	}

	// 2. branchDSN: 無効クエリ・未存在・wake失敗・not_routable・wakeなしpaused・他ノード転送では記録せず、成功時のみ記録する。
	resetCounts()
	seed("b-dsn-ready", domain.BranchReady, "")
	seed("b-dsn-paused", domain.BranchPaused, "")
	seed("b-dsn-paused-wake", domain.BranchPaused, "")
	seed("b-dsn-wakefail", domain.BranchPaused, "")

	if resp, _ := send(t, f.srv.Handler(false), "GET", "/v1/branches/b-dsn-ready/dsn?wake=notabool", nil, bearer("t-branches")); resp.StatusCode != 400 {
		t.Fatalf("dsn invalid query = %d", resp.StatusCode)
	}
	if resp, _ := send(t, f.srv.Handler(false), "GET", "/v1/branches/no-such/dsn", nil, bearer("t-branches")); resp.StatusCode != 404 {
		t.Fatalf("dsn missing = %d", resp.StatusCode)
	}
	f.branches.fail = errors.New("resume boom")
	if resp, _ := send(t, f.srv.Handler(false), "GET", "/v1/branches/b-dsn-wakefail/dsn?wake=true", nil, bearer("t-branches")); resp.StatusCode != 409 {
		t.Fatalf("dsn wake fail = %d", resp.StatusCode)
	}
	f.branches.fail = nil
	if resp, _ := send(t, f.srv.Handler(false), "GET", "/v1/branches/b-dsn-ready/dsn?via=proxy", nil, bearer("t-branches")); resp.StatusCode != 409 {
		t.Fatalf("dsn not_routable = %d", resp.StatusCode)
	}
	if resp, _ := send(t, f.srv.Handler(false), "GET", "/v1/branches/b-dsn-paused/dsn", nil, bearer("t-branches")); resp.StatusCode != 200 {
		t.Fatalf("dsn paused without wake = %d", resp.StatusCode)
	}
	a, act, _ = counts()
	if len(a) != 0 || len(act) != 0 {
		t.Fatalf("branchDSN failures/paused-no-wake recorded access=%v activity=%v", a, act)
	}

	if resp, _ := send(t, f.srv.Handler(false), "GET", "/v1/branches/b-dsn-ready/dsn", nil, bearer("t-branches")); resp.StatusCode != 200 {
		t.Fatalf("dsn ready = %d", resp.StatusCode)
	}
	if resp, _ := send(t, f.srv.Handler(false), "GET", "/v1/branches/b-dsn-paused-wake/dsn?wake=true", nil, bearer("t-branches")); resp.StatusCode != 200 {
		t.Fatalf("dsn wake = %d", resp.StatusCode)
	}
	a, act, _ = counts()
	if len(a) != 2 || len(act) != 2 {
		t.Fatalf("branchDSN successes want 2 access & 2 activity, got access=%v activity=%v", a, act)
	}

	// 3. resetBranch: 無効クエリ・未存在・wake失敗・Reset不可・Reset失敗では記録せず、Reset成功時のみ access と ready を記録する。
	resetCounts()
	seed("b-rst-ready", domain.BranchReady, "")
	seed("b-rst-paused", domain.BranchPaused, "")
	seed("b-rst-wakefail", domain.BranchPaused, "")
	seed("b-rst-opfail", domain.BranchReady, "")
	seed("b-rst-wakeok", domain.BranchPaused, "")

	if resp, _ := send(t, f.srv.Handler(false), "POST", "/v1/branches/b-rst-ready/reset?wake=notabool", nil, bearer("t-branches")); resp.StatusCode != 400 {
		t.Fatalf("reset invalid query = %d", resp.StatusCode)
	}
	if resp, _ := send(t, f.srv.Handler(false), "POST", "/v1/branches/no-such/reset", nil, bearer("t-branches")); resp.StatusCode != 404 {
		t.Fatalf("reset missing = %d", resp.StatusCode)
	}
	if resp, _ := send(t, f.srv.Handler(false), "POST", "/v1/branches/b-rst-paused/reset", nil, bearer("t-branches")); resp.StatusCode != 409 {
		t.Fatalf("reset paused without wake = %d", resp.StatusCode)
	}
	f.branches.fail = errors.New("resume boom")
	if resp, _ := send(t, f.srv.Handler(false), "POST", "/v1/branches/b-rst-wakefail/reset?wake=true", nil, bearer("t-branches")); resp.StatusCode != 409 {
		t.Fatalf("reset wake fail = %d", resp.StatusCode)
	}
	f.branches.fail = nil
	f.branches.resetErr = errors.New("zfs rollback failed")
	if resp, body := send(t, f.srv.Handler(false), "POST", "/v1/branches/b-rst-opfail/reset", nil, bearer("t-branches")); resp.StatusCode != 202 {
		t.Fatalf("reset op fail start = %d", resp.StatusCode)
	} else {
		f.waitOp(t, body["id"].(string))
	}
	f.branches.resetErr = nil
	a, act, _ = counts()
	if len(a) != 0 || len(act) != 0 {
		t.Fatalf("resetBranch failures recorded access=%v activity=%v", a, act)
	}

	if resp, body := send(t, f.srv.Handler(false), "POST", "/v1/branches/b-rst-ready/reset", nil, bearer("t-branches")); resp.StatusCode != 202 {
		t.Fatalf("reset ready = %d", resp.StatusCode)
	} else {
		f.waitOp(t, body["id"].(string))
	}
	if resp, body := send(t, f.srv.Handler(false), "POST", "/v1/branches/b-rst-wakeok/reset?wake=true", nil, bearer("t-branches")); resp.StatusCode != 202 {
		t.Fatalf("reset wake = %d", resp.StatusCode)
	} else {
		f.waitOp(t, body["id"].(string))
	}
	a, act, rdy = counts()
	if len(a) != 2 || len(act) != 0 || len(rdy) < 2 {
		t.Fatalf("resetBranch successes access=%v activity=%v ready=%v", a, act, rdy)
	}

	// 4. queryBranch: feature_not_supported や SQL 実行エラー (422) では activity/access を記録しない。
	resetCounts()
	seed("b-qry-ready", domain.BranchReady, "")
	q.noSQL = true
	if resp, _ := send(t, f.srv.Handler(false), "POST", "/v1/branches/b-qry-ready/query", map[string]any{"sql": "SELECT 1"}, bearer("t-branches")); resp.StatusCode != 409 {
		t.Fatalf("query noSQL = %d", resp.StatusCode)
	}
	q.noSQL = false
	q.err = errors.New("syntax error")
	if resp, _ := send(t, f.srv.Handler(false), "POST", "/v1/branches/b-qry-ready/query", map[string]any{"sql": "BAD"}, bearer("t-branches")); resp.StatusCode != 422 {
		t.Fatalf("query sql err = %d", resp.StatusCode)
	}
	q.err = nil
	a, act, _ = counts()
	if len(a) != 0 || len(act) != 0 {
		t.Fatalf("queryBranch failures recorded access=%v activity=%v", a, act)
	}
	if resp, _ := send(t, f.srv.Handler(false), "POST", "/v1/branches/b-qry-ready/query", map[string]any{"sql": "SELECT 1"}, bearer("t-branches")); resp.StatusCode != 200 {
		t.Fatalf("query ok = %d", resp.StatusCode)
	}
	a, act, _ = counts()
	if len(a) != 1 || len(act) != 1 {
		t.Fatalf("queryBranch success access=%v activity=%v", a, act)
	}

	// 5. createTunnel: 失敗時に記録しない。
	resetCounts()
	seed("b-tun-fail", domain.BranchPaused, "")
	f.branches.fail = errors.New("resume boom")
	if resp, _ := send(t, f.srv.Handler(false), "POST", "/v1/branches/b-tun-fail/tunnels?wake=true", nil, bearer("t-branches")); resp.StatusCode != 409 {
		t.Fatalf("tunnel wake fail = %d", resp.StatusCode)
	}
	f.branches.fail = nil
	a, act, _ = counts()
	if len(a) != 0 || len(act) != 0 {
		t.Fatalf("createTunnel failure recorded access=%v activity=%v", a, act)
	}

	// 6. 他ノード転送: branchDSN(wake), resetBranch(ready/paused), createTunnel(ready), queryBranch(ready/paused) は転送元で記録しない。
	resetCounts()
	fc := &fakeCluster{
		status: httpapi.ClusterStatus{Mode: "cluster", Leader: "n1", Protocol: domain.ProtocolAutoPause, Nodes: []httpapi.NodeStatus{{Name: "n1"}, {Name: "n2"}}},
	}
	f.srv.Node = "n1"
	f.srv.Cluster = fc
	seed("b-rem-ready", domain.BranchReady, "n2")
	seed("b-rem-paused", domain.BranchPaused, "n2")

	for _, req := range []struct {
		method, path string
		body         any
	}{
		{"GET", "/v1/branches/b-rem-paused/dsn?wake=true", nil},
		{"POST", "/v1/branches/b-rem-ready/reset", nil},
		{"POST", "/v1/branches/b-rem-paused/reset?wake=true", nil},
		{"POST", "/v1/branches/b-rem-ready/tunnels", nil},
		{"POST", "/v1/branches/b-rem-ready/query", map[string]any{"sql": "SELECT 1"}},
		{"POST", "/v1/branches/b-rem-paused/query", map[string]any{"sql": "SELECT 1", "wake": true}},
	} {
		before := len(fc.forwarded)
		_, _ = send(t, f.srv.Handler(false), req.method, req.path, req.body, bearer("t-branches"))
		if len(fc.forwarded) == before {
			t.Errorf("%s %s did not forward to remote node", req.method, req.path)
		}
	}
	a, act, _ = counts()
	if len(a) != 0 || len(act) != 0 {
		t.Fatalf("forwarded requests recorded access=%v activity=%v on forwarding node", a, act)
	}

	// ready なリモートブランチへの branchDSN は非転送で DSN を返し、アクセス時刻のみ記録して他ノードの OnBranchActivity は呼ばない。
	resetCounts()
	if resp, body := send(t, f.srv.Handler(false), "GET", "/v1/branches/b-rem-ready/dsn", nil, bearer("t-branches")); resp.StatusCode != 200 || body["dsn"] == "" {
		t.Fatalf("remote ready dsn = %d %v", resp.StatusCode, body)
	}
	if resp, body := send(t, f.srv.Handler(false), "GET", "/v1/branches/b-rem-ready/dsn?wake=true", nil, bearer("t-branches")); resp.StatusCode != 200 || body["dsn"] == "" {
		t.Fatalf("remote ready dsn wake=true = %d %v", resp.StatusCode, body)
	}
	a, act, _ = counts()
	if len(a) != 2 || len(act) != 0 {
		t.Fatalf("remote ready dsn want 2 access and 0 local activity, got access=%v activity=%v", a, act)
	}
}
