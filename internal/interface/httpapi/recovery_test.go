package httpapi_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/db-branch/db-branch/pkg/ext"
)

// brokenModule is a module whose process is gone or hung: its calls fail with
// something that is not an answer (neither "no" nor "yes").
type brokenModule struct{}

var errModuleGone = errors.New("connection is shut down")

func (brokenModule) Authenticate(context.Context, ext.Credentials) (ext.Principal, error) {
	return ext.Principal{}, errModuleGone
}
func (brokenModule) Authorize(context.Context, ext.Principal, string, ext.Resource) error {
	return errModuleGone
}
func (brokenModule) ResolvePrincipal(context.Context, ext.Principal) (ext.Principal, error) {
	return ext.Principal{}, errModuleGone
}

// refusingModule answers: it refuses the built-in admin on purpose.
type refusingModule struct{ brokenModule }

func (refusingModule) Authenticate(context.Context, ext.Credentials) (ext.Principal, error) {
	return ext.Principal{}, errors.Join(ext.ErrUnauthenticated, ext.ErrStopAuth)
}
func (refusingModule) Authorize(context.Context, ext.Principal, string, ext.Resource) error {
	return ext.ErrForbidden
}
func (refusingModule) ResolvePrincipal(context.Context, ext.Principal) (ext.Principal, error) {
	return ext.Principal{}, ext.ErrUnauthenticated
}

func brokenExt(sink ext.AuditSink) ext.Module {
	m := brokenModule{}
	return ext.Module{Authenticator: m, Authorizer: m, PrincipalResolver: m, AuditSink: sink}
}

func adminLogin(t *testing.T, h http.Handler, user, password string) (*http.Response, map[string]any) {
	t.Helper()
	return send(t, h, "POST", "/v1/auth/login", map[string]any{"username": user, "password": password}, nil)
}

func TestRecovery_モジュールが応答しなくても組み込みadminはパスワードでログインして画面に入れる(t *testing.T) {
	f := newFixture(t)
	sink := &recordingSink{}
	f.srv.Ext = brokenExt(sink)
	h := f.srv.Handler(false)

	resp, body := adminLogin(t, h, "admin", "correct horse battery")
	if resp.StatusCode != 200 {
		t.Fatalf("login with the module down: %d %v", resp.StatusCode, body)
	}
	var cookie *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == "dbb_session" {
			cookie = c
		}
	}
	if cookie == nil {
		t.Fatal("no session cookie")
	}
	// The session works although the module can neither resolve nor authorize.
	for _, path := range []string{"/v1/branches", "/v1/auth/session"} {
		if resp, body := send(t, h, "GET", path, nil, withSession(cookie, "")); resp.StatusCode != 200 {
			t.Errorf("GET %s with the module down: %d %v", path, resp.StatusCode, body)
		}
	}
	// The way in is on record, and says it was the fallback.
	found := false
	for _, a := range sink.actions() {
		if strings.HasPrefix(a, "auth.login:admin:auth/builtin-fallback:ok") {
			found = true
		}
	}
	if !found {
		t.Errorf("audit lacks the fallback sign-in: %v", sink.actions())
	}
}

func TestRecovery_パスワードが違えばモジュールが落ちていても入れない(t *testing.T) {
	f := newFixture(t)
	f.srv.Ext = brokenExt(nil)
	if resp, _ := adminLogin(t, f.srv.Handler(false), "admin", "wrong password here"); resp.StatusCode != 401 {
		t.Errorf("wrong password with the module down: %d", resp.StatusCode)
	}
}

func TestRecovery_救済はadminだけで他の名前は落ちたモジュールの陰で通らない(t *testing.T) {
	f := newFixture(t)
	f.srv.Ext = brokenExt(nil)
	h := f.srv.Handler(false)
	for _, user := range []string{"alice@example.com", "viewer", "root"} {
		if resp, _ := adminLogin(t, h, user, "correct horse battery"); resp.StatusCode == 200 {
			t.Errorf("%q signed in while the module was down", user)
		}
	}
}

func TestRecovery_モジュールが答えて断ったadminは通さない(t *testing.T) {
	f := newFixture(t)
	m := refusingModule{}
	f.srv.Ext = ext.Module{Authenticator: m, Authorizer: m, PrincipalResolver: m}
	if resp, _ := adminLogin(t, f.srv.Handler(false), "admin", "correct horse battery"); resp.StatusCode != 401 {
		t.Errorf("a module's refusal is policy, not a failure: %d", resp.StatusCode)
	}
}

func TestRecovery_モジュールが答えて断る認可と解決はadminにも効く(t *testing.T) {
	f := newFixture(t)
	f.srv.Ext = ext.Module{}
	h := f.srv.Handler(false)
	cookie, _ := login(t, f)
	m := refusingModule{}
	f.srv.Ext = ext.Module{Authorizer: m}
	if resp, _ := send(t, h, "GET", "/v1/branches", nil, withSession(cookie, "")); resp.StatusCode != 403 {
		t.Errorf("a forbidding module: %d", resp.StatusCode)
	}
	f.srv.Ext = ext.Module{PrincipalResolver: m}
	if resp, _ := send(t, h, "GET", "/v1/branches", nil, withSession(cookie, "")); resp.StatusCode != 401 {
		t.Errorf("a module that rejects the session: %d", resp.StatusCode)
	}
}

func TestRecovery_落ちたモジュールはadmin以外の認可を許さない(t *testing.T) {
	f := newFixture(t)
	m := brokenModule{}
	// A token of another identity is resolved and authorized by the module only.
	f.srv.Ext = ext.Module{Authenticator: moduleAuth{}, Authorizer: m, PrincipalResolver: m}
	h := f.srv.Handler(false)
	if resp, _ := send(t, h, "GET", "/v1/branches", nil, bearer("t-viewer")); resp.StatusCode == 200 {
		t.Errorf("a module user got in while the module was down: %d", resp.StatusCode)
	}
}

func TestRecovery_監査が止まっていてもライセンスは差し替えられるが他の変更は止まったまま(t *testing.T) {
	f := newFixture(t)
	f.srv.Licensing = &fakeLicensing{}
	f.srv.Ext = ext.Module{AuditSink: &recordingSink{err: errors.New("audit is not recording")}}
	f.srv.AuditFailClosed = func() bool { return true }
	h := f.srv.Handler(false)
	cookie, csrf := login(t, f)

	if resp, body := send(t, h, "PUT", "/v1/license", map[string]any{"key": "good"}, withSession(cookie, csrf)); resp.StatusCode != 200 {
		t.Errorf("replacing the licence while the audit log is down: %d %v", resp.StatusCode, body)
	}
	if resp, body := send(t, h, "POST", "/v1/bases/prod/stop", nil, withSession(cookie, csrf)); resp.StatusCode != 503 || errCode(body) != "audit_unavailable" {
		t.Errorf("another change must still fail closed: %d %v", resp.StatusCode, body)
	}
}

func TestRecovery_モジュールが揃わないノードでもライセンスとモジュールとユーザーの画面に入れる(t *testing.T) {
	f := newFixture(t)
	f.srv.Licensing = &fakeLicensing{}
	f.srv.PendingModules = func() []string { return []string{"auth"} }
	h := f.srv.Handler(false)
	cookie, _ := login(t, f)
	for _, path := range []string{"/v1/license", "/v1/modules", "/v1/users"} {
		resp, body := send(t, h, "GET", path, nil, withSession(cookie, ""))
		if errCode(body) == "modules_pending" {
			t.Errorf("GET %s is closed while a module is pending: %d %v", path, resp.StatusCode, body)
		}
	}
}

func TestRecovery_救済のログは警告として残し繰り返しは間引く(t *testing.T) {
	f := newFixture(t)
	var logged bytes.Buffer
	f.srv.Log = slog.New(slog.NewTextHandler(&logged, nil))
	f.srv.Ext = brokenExt(nil)
	h := f.srv.Handler(false)
	cookie, csrf := login(t, f)
	_ = csrf
	for i := 0; i < 3; i++ {
		send(t, h, "GET", "/v1/branches", nil, withSession(cookie, ""))
	}
	out := logged.String()
	if n := strings.Count(out, "a module did not answer"); n != 1 || !strings.Contains(out, "level=WARN") || !strings.Contains(out, "connection is shut down") {
		t.Errorf("want one warning naming the failure, got %d:\n%s", n, out)
	}
}
