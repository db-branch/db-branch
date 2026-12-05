package httpapi_test

import (
	"context"
	"io"
	"net/http/httptest"

	"errors"
	"github.com/db-branch/db-branch/internal/interface/httpapi"
	"net/http"
	"strings"
	"testing"

	"github.com/db-branch/db-branch/pkg/ext"
)

func TestAudit_401認証失敗とCSRF拒否とMCP拒否がAuditSinkに記録される(t *testing.T) {
	f := newFixture(t)
	sink := &recordingSink{}
	f.srv.Ext = ext.Module{Authenticator: moduleAuth{}, Authorizer: viewerReadsOnly{}, AuditSink: sink}
	h := f.srv.Handler(false)
	cookie, _ := login(t, f)
	sink.reset()

	if resp, _ := send(t, h, "GET", "/v1/branches", nil, bearer("nope")); resp.StatusCode != 401 {
		t.Fatalf("bad token: %d", resp.StatusCode)
	}
	if resp, _ := send(t, h, "GET", "/v1/branches", nil, withSession(&http.Cookie{Name: "dbb_session", Value: "stale"}, "")); resp.StatusCode != 401 {
		t.Fatalf("bad session: %d", resp.StatusCode)
	}
	if resp, _ := send(t, h, "POST", "/v1/bases/prod/stop", nil, withSession(cookie, "")); resp.StatusCode != 403 {
		t.Fatalf("csrf: %d", resp.StatusCode)
	}
	if resp, _ := send(t, h, "POST", "/v1/mcp", map[string]any{}, bearer("t-viewer")); resp.StatusCode != 403 {
		t.Fatalf("mcp: %d", resp.StatusCode)
	}
	got := strings.Join(sink.actions(), " ")
	want := "auth.token:anonymous:auth/:denied auth.session:anonymous:auth/:denied auth.csrf:admin:auth/:denied mcp.use:token:viewer:mcp/:denied"
	if got != want {
		t.Errorf("audit = %s\nwant    %s", got, want)
	}
}

func TestMCP_modules_pending中はMCPも断る(t *testing.T) {
	f := newFixture(t)
	f.srv.PendingModules = func() []string { return []string{"audit"} }
	f.srv.TokenAuth = &fakeTokens{}
	resp, body := send(t, f.srv.Handler(false), "POST", "/v1/mcp", map[string]any{}, bearer("t-full"))
	if resp.StatusCode != 503 || errCode(body) != "modules_pending" {
		t.Errorf("%d %v", resp.StatusCode, body)
	}
}

func TestAudit_tokens削除やsettings更新やbackup取得のリソースIDとプレフィックス解決後ブランチ名が記録される(t *testing.T) {
	f := newFixture(t)
	sink := &recordingSink{}
	f.srv.Ext = ext.Module{AuditSink: sink}
	f.srv.Tokens = &fakeTokens{}
	f.srv.Backups = &fakeBackups{}
	f.do(t, "DELETE", "/v1/tokens/x", nil)
	f.do(t, "PUT", "/v1/settings/core", map[string]any{"values": map[string]string{}})
	f.do(t, "GET", "/v1/backups/db-branch-n1-20261110T030000Z.json.gz", nil)
	f.do(t, "DELETE", "/v1/runtimes/mysql/8.4.13", nil)
	got := strings.Join(sink.actions(), " ")
	for _, want := range []string{
		"token.write:local:token/x:ok",
		"setting.write:local:setting/core:",
		"backup.download:local:backup/db-branch-n1-20261110T030000Z.json.gz:",
		"runtime.remove:local:runtime/mysql@8.4.13:",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("audit lacks %q: %s", want, got)
		}
	}

	o := ownedFixture(t)
	osink := &recordingSink{}
	o.srv.Ext.AuditSink = osink
	if resp, body := createAs(t, o.srv.Handler(false), "alice", map[string]any{"name": "test"}); resp.StatusCode != 202 {
		t.Fatalf("%d %v", resp.StatusCode, body)
	}
	if got := strings.Join(osink.actions(), " "); !strings.Contains(got, "branch.create:sso:alice:branch/alice-test:") {
		t.Errorf("the resolved name is audited: %s", got)
	}
}

func TestAudit_Fail_closed設定では記録できない変更を実行せず503で断る(t *testing.T) {
	f := newFixture(t)
	sink := &recordingSink{err: errors.New("siem down")}
	f.srv.Ext = ext.Module{AuditSink: sink}
	f.srv.TokenAuth = &fakeTokens{}
	closed := true
	f.srv.AuditFailClosed = func() bool { return closed }
	h := f.srv.Handler(false)

	resp, body := send(t, h, "POST", "/v1/bases/prod/stop", nil, bearer("t-full"))
	if resp.StatusCode != 503 || errCode(body) != "audit_unavailable" {
		t.Fatalf("closed: %d %v", resp.StatusCode, body)
	}
	if len(f.branches.calls) != 0 {
		t.Error("the change ran although it could not be audited")
	}
	if got := sink.actions(); len(got) != 1 || !strings.HasSuffix(got[0], ":"+ext.OutcomeAttempt) {
		t.Errorf("the intent is recorded first: %v", got)
	}
	if resp, _ := send(t, h, "GET", "/v1/branches", nil, bearer("t-full")); resp.StatusCode != 200 {
		t.Errorf("unaudited reads still work: %d", resp.StatusCode)
	}
	// The local socket is the way back in: it never fails closed, so an
	// admin can turn the setting off while the sink is down.
	if resp, _ := f.do(t, "POST", "/v1/bases/prod/stop", nil); resp.StatusCode != 204 {
		t.Errorf("socket: %d", resp.StatusCode)
	}
	closed = false
	if resp, _ := send(t, h, "POST", "/v1/bases/prod/stop", nil, bearer("t-full")); resp.StatusCode != 204 {
		t.Errorf("fail-open (the default) keeps going: %d", resp.StatusCode)
	}
}

func TestMCP_サイズ上限超過ボディを413で拒否する(t *testing.T) {
	f := newFixture(t)
	f.srv.TokenAuth = &fakeTokens{}
	h := f.srv.Handler(false)
	big := strings.Repeat("x", httpapi.MCPMaxBody+1)
	for name, body := range map[string]io.Reader{
		"Content-Length あり": strings.NewReader(big),
		"chunked":           io.NopCloser(strings.NewReader(big)),
	} {
		req := httptest.NewRequest("POST", "/v1/mcp", body)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer t-full")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 413 {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body.String())
		}
	}
}

func TestAudit_監査ログの閲覧CSV出力verifyが監査対象となりuiとstatusは対象外(t *testing.T) {
	f := newFixture(t)
	sink := &recordingSink{}
	f.srv.ExtHandlers = map[string]ext.Handler{"audit": &moduleAPI{}}
	f.srv.Ext = ext.Module{Authorizer: viewerReadsOnly{}, AuditSink: sink}
	f.srv.TokenAuth = &fakeTokens{}
	closed := true
	f.srv.AuditFailClosed = func() bool { return closed }
	h := f.srv.Handler(false)
	cookie, _ := login(t, f)
	sink.reset()

	for _, path := range []string{"/v1/ext/audit/events", "/v1/ext/audit/events.csv", "/v1/ext/audit/verify"} {
		resp, _ := send(t, h, "GET", path, nil, withSession(cookie, ""))
		if resp.StatusCode != 201 {
			t.Fatalf("%s: status %d", path, resp.StatusCode)
		}
	}
	got := strings.Join(sink.actions(), " ")
	for _, want := range []string{
		"ext.audit.read:admin:ext/audit/events:attempt",
		"ext.audit.read:admin:ext/audit/events:ok",
		"ext.audit.read:admin:ext/audit/events.csv:attempt",
		"ext.audit.read:admin:ext/audit/events.csv:ok",
		"ext.audit.read:admin:ext/audit/verify:attempt",
		"ext.audit.read:admin:ext/audit/verify:ok",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %s", want, got)
		}
	}

	sink.reset()
	// UI assets and /status must not flood the audit log.
	for _, path := range []string{"/v1/ext/audit/ui/", "/v1/ext/audit/status"} {
		if resp, _ := send(t, h, "GET", path, nil, withSession(cookie, "")); resp.StatusCode >= 400 {
			t.Fatalf("%s: status %d", path, resp.StatusCode)
		}
	}
	if len(sink.events) != 0 {
		t.Errorf("ui and status should not be audited, got %v", sink.actions())
	}

	// Denied reads are still audited as denied.
	if resp, _ := send(t, h, "GET", "/v1/ext/audit/events", nil, bearer("t-branches")); resp.StatusCode != 403 {
		t.Fatalf("branches token read: %d", resp.StatusCode)
	}
	if got := sink.actions(); len(got) != 1 || got[0] != "ext.audit.read:token:dev:ext/audit/events:denied" {
		t.Errorf("denied audit read = %v", got)
	}
}

func TestAudit_Fail_closedでauditモジュール未起動や異常時はAuditSink不在でも503で拒否する(t *testing.T) {
	f := newFixture(t)
	f.srv.TokenAuth = &fakeTokens{}
	f.srv.AuditFailClosed = func() bool { return true }
	f.srv.PendingModules = func() []string { return []string{"audit"} }
	h := f.srv.Handler(false)

	// Even moduleExempt mutating calls (like settings) must be refused over HTTPS when audit is pending/broken under fail_closed.
	resp, body := send(t, h, "PUT", "/v1/settings/core", map[string]any{"values": map[string]string{}}, bearer("t-full"))
	if resp.StatusCode != 503 || errCode(body) != "audit_unavailable" {
		t.Fatalf("pending audit under fail_closed: %d %v", resp.StatusCode, body)
	}

	// Also when ModuleProblems reports an audit error without an AuditSink.
	f.srv.PendingModules = nil
	f.srv.ModuleProblems = func() map[string]string { return map[string]string{"audit": "load failed"} }
	resp, body = send(t, h, "POST", "/v1/bases/prod/stop", nil, bearer("t-full"))
	if resp.StatusCode != 503 || errCode(body) != "audit_unavailable" {
		t.Fatalf("audit problem under fail_closed: %d %v", resp.StatusCode, body)
	}

	// Local socket remains fail-open so admin can recover.
	if resp, _ := f.do(t, "POST", "/v1/bases/prod/stop", nil); resp.StatusCode != 204 {
		t.Fatalf("local socket should stay open: %d", resp.StatusCode)
	}
}

func TestAudit_fail_closed下では監査ログ閲覧CSV出力verifyもAuditSink失敗や未起動時に503で拒否されパス正規化も効く(t *testing.T) {
	f := newFixture(t)
	f.srv.ExtHandlers = map[string]ext.Handler{"audit": &moduleAPI{}}
	f.srv.Ext = ext.Module{AuditSink: &recordingSink{err: errors.New("not licensed")}}
	f.srv.TokenAuth = &fakeTokens{}
	f.srv.AuditFailClosed = func() bool { return true }
	h := f.srv.Handler(false)

	for _, path := range []string{"/v1/ext/audit/events", "/v1/ext/audit/events.csv", "/v1/ext/audit/verify"} {
		resp, body := send(t, h, "GET", path, nil, bearer("t-full"))
		if resp.StatusCode != 503 || errCode(body) != "audit_unavailable" {
			t.Fatalf("%s when AuditSink errors under fail_closed: %d %v", path, resp.StatusCode, body)
		}
	}

	// Normalized path via ModuleAPI (./events) must still be audited.
	sink := &recordingSink{}
	f.srv.Ext = ext.Module{AuditSink: sink}
	api := f.srv.ModuleAPI("audit")
	resp, err := api.Call(t.Context(), ext.Request{
		Method:    "GET",
		Path:      "/./events",
		Principal: ext.Principal{ID: "admin", Roles: []string{"admin"}},
	})
	if err != nil || resp.Status != 201 {
		t.Fatalf("ModuleAPI ./events: status=%d err=%v", resp.Status, err)
	}
	if got := strings.Join(sink.actions(), " "); !strings.Contains(got, "ext.audit.read:admin:ext/audit/events:ok") {
		t.Errorf("normalized ./events should be audited, got %s", got)
	}
}

func TestAudit_Fail_closedは監査が使えないライセンスでは業務を止めない(t *testing.T) {
	// Free, Team, an expired key, or no audit module at all: audit.fail_closed
	// never refuses a change, and the audit log stays readable.
	for _, c := range []struct {
		name  string
		setup func(f *fixture)
	}{
		{"module failed", func(f *fixture) {
			f.srv.ModuleProblems = func() map[string]string { return map[string]string{"audit": "load failed"} }
		}},
		{"sink refuses", func(f *fixture) {
			f.srv.Ext = ext.Module{AuditSink: &recordingSink{err: errors.New("not licensed")}}
		}},
	} {
		f := newFixture(t)
		f.srv.TokenAuth = &fakeTokens{}
		f.srv.ExtHandlers = map[string]ext.Handler{"audit": &moduleAPI{}}
		f.srv.AuditFailClosed = func() bool { return true }
		c.setup(f)
		h := f.srv.Handler(false)

		f.srv.AuditLicensed = func(context.Context) bool { return false }
		if resp, body := send(t, h, "POST", "/v1/bases/prod/stop", nil, bearer("t-full")); resp.StatusCode == 503 {
			t.Errorf("%s, not licensed: a change was refused for want of a trail: %v", c.name, body)
		}
		for _, path := range []string{"/v1/ext/audit/events", "/v1/ext/audit/events.csv", "/v1/ext/audit/verify"} {
			if resp, body := send(t, h, "GET", path, nil, bearer("t-full")); resp.StatusCode == 503 {
				t.Errorf("%s, not licensed: reading %s was refused: %v", c.name, path, body)
			}
		}

		// With a Business licence the same state still closes.
		f.srv.AuditLicensed = func(context.Context) bool { return true }
		if resp, body := send(t, h, "POST", "/v1/bases/prod/stop", nil, bearer("t-full")); resp.StatusCode != 503 || errCode(body) != "audit_unavailable" {
			t.Errorf("%s, licensed: want 503 audit_unavailable, got %d %v", c.name, resp.StatusCode, body)
		}
	}
}
