package httpapi_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/filestore"
	"github.com/db-branch/db-branch/internal/interface/httpapi"
	"github.com/db-branch/db-branch/internal/usecase/oauth"
	"github.com/db-branch/db-branch/internal/usecase/seats"
	"github.com/db-branch/db-branch/internal/usecase/token"
	"github.com/db-branch/db-branch/pkg/ext"
)

func oauthFixture(t *testing.T, clock func() time.Time) (*fixture, *filestore.Store, *oauth.Service, *token.Service, *recordingSink) {
	t.Helper()
	f := newFixture(t)
	fs := &filestore.Store{Path: filepath.Join(t.TempDir(), "state.json")}
	if clock == nil {
		clock = time.Now
	}
	oa := &oauth.Service{Store: fs, Clock: clock, Settle: time.Millisecond}
	tk := &token.Service{Store: fs, Clock: clock, Settle: time.Millisecond}
	sink := &recordingSink{}
	f.srv.OAuth = oa
	f.srv.Tokens = tk
	f.srv.TokenAuth = tk
	f.srv.Ext = ext.Module{AuditSink: sink}
	f.srv.Providers = providersOf(&fakeQuery{})
	f.srv.Auth.Users = fs
	if err := f.srv.Auth.SetPassword("correct horse battery"); err != nil {
		t.Fatal(err)
	}
	return f, fs, oa, tk, sink
}

func pkceS256(verifier string) string {
	h := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(h[:])
}

func TestMCPOAuth_401とメタデータとDCRと同意フローでMCPツールが動く(t *testing.T) {
	httpapi.MCPPoll = time.Millisecond
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	f, _, _, _, sink := oauthFixture(t, func() time.Time { return now })
	h := f.srv.Handler(false)

	// 1. Unauthenticated POST /v1/mcp -> 401 + WWW-Authenticate with resource_metadata.
	req := httptest.NewRequest("POST", "https://192.0.2.10/v1/mcp", strings.NewReader(`{}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 401 {
		t.Fatalf("unauth /v1/mcp = %d", rec.Code)
	}
	www := rec.Header().Get("WWW-Authenticate")
	if !strings.Contains(www, `resource_metadata="https://192.0.2.10/.well-known/oauth-protected-resource/v1/mcp"`) {
		t.Fatalf("WWW-Authenticate = %q", www)
	}

	// 2. Host validation: untrusted Host header is rejected with 400 and never produces issuer/resource.
	badHostReq := httptest.NewRequest("GET", "https://evil.attacker.example/.well-known/oauth-authorization-server", nil)
	badRec := httptest.NewRecorder()
	h.ServeHTTP(badRec, badHostReq)
	if badRec.Code != 400 {
		t.Fatalf("untrusted Host = %d, want 400", badRec.Code)
	}

	// 3. Discovery endpoints (RFC 9728 & RFC 8414).
	_, prm := send(t, h, "GET", "https://192.0.2.10/.well-known/oauth-protected-resource/v1/mcp", nil, nil)
	if prm["resource"] != "https://192.0.2.10/v1/mcp" {
		t.Fatalf("PRM = %v", prm)
	}
	_, prmRoot := send(t, h, "GET", "https://192.0.2.10/.well-known/oauth-protected-resource", nil, nil)
	if prmRoot["resource"] != "https://192.0.2.10/v1/mcp" {
		t.Fatalf("PRM root = %v", prmRoot)
	}
	_, asm := send(t, h, "GET", "https://192.0.2.10/.well-known/oauth-authorization-server", nil, nil)
	if asm["issuer"] != "https://192.0.2.10" || asm["registration_endpoint"] != "https://192.0.2.10/oauth/register" ||
		asm["client_id_metadata_document_supported"] != nil {
		t.Fatalf("ASM = %v", asm)
	}

	// 4. DCR (RFC 7591).
	regResp, regBody := send(t, h, "POST", "https://192.0.2.10/oauth/register", map[string]any{
		"client_name":   "Claude Code",
		"redirect_uris": []string{"http://127.0.0.1:54321/callback"},
		"software_id":   "claude-code", // unknown RFC 7591 metadata must be tolerated
	}, nil)
	if regResp.StatusCode != 201 {
		t.Fatalf("DCR = %d %v", regResp.StatusCode, regBody)
	}
	clientID := regBody["client_id"].(string)

	// 5. Authorize -> sets flow cookie and redirects to /oauth/consent?flow=...
	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	authURL := "https://192.0.2.10/oauth/authorize?" + url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {"http://127.0.0.1:54321/callback"},
		"code_challenge":        {pkceS256(verifier)},
		"code_challenge_method": {"S256"},
		"state":                 {"st-123"},
		"resource":              {"https://192.0.2.10/v1/mcp"},
		"scope":                 {"branches"},
	}.Encode()
	authReq := httptest.NewRequest("GET", authURL, nil)
	authRec := httptest.NewRecorder()
	h.ServeHTTP(authRec, authReq)
	if authRec.Code != http.StatusFound {
		t.Fatalf("authorize = %d %s", authRec.Code, authRec.Body.String())
	}
	loc, _ := url.Parse(authRec.Header().Get("Location"))
	flowID := loc.Query().Get("flow")
	if loc.Path != "/oauth/consent" || flowID == "" {
		t.Fatalf("Location = %q", authRec.Header().Get("Location"))
	}
	var flowCookie *http.Cookie
	for _, c := range authRec.Result().Cookies() {
		if c.Name == "dbb_oauth_"+flowID {
			flowCookie = c
		}
	}
	if flowCookie == nil || !flowCookie.HttpOnly || !flowCookie.Secure {
		t.Fatalf("missing secure HttpOnly flow cookie: %+v", flowCookie)
	}

	// 6. Login as admin -> GET /v1/oauth/consent -> POST /v1/oauth/consent (approve).
	sessCookie, csrf := login(t, f)
	withConsent := func(r *http.Request) {
		withSession(sessCookie, csrf)(r)
		r.AddCookie(flowCookie)
	}
	cResp, cBody := send(t, h, "GET", "https://192.0.2.10/v1/oauth/consent?flow="+flowID, nil, withConsent)
	if cResp.StatusCode != 200 || cBody["client_name"] != "Claude Code" || cBody["client_verified"] != false || cBody["redirect_host"] != "127.0.0.1:54321" {
		t.Fatalf("GET consent = %d %v", cResp.StatusCode, cBody)
	}
	pResp, pBody := send(t, h, "POST", "https://192.0.2.10/v1/oauth/consent", map[string]any{"flow": flowID, "decision": "approve"}, withConsent)
	if pResp.StatusCode != 200 {
		t.Fatalf("POST consent = %d %v", pResp.StatusCode, pBody)
	}
	cbURL, _ := url.Parse(pBody["redirect_to"].(string))
	if cbURL.Query().Get("state") != "st-123" || cbURL.Query().Get("iss") != "https://192.0.2.10" {
		t.Fatalf("callback URL = %q", pBody["redirect_to"])
	}
	code := cbURL.Query().Get("code")

	// 7. POST /oauth/token (authorization_code).
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {"http://127.0.0.1:54321/callback"},
		"client_id":     {clientID},
		"code_verifier": {verifier},
		"resource":      {"https://192.0.2.10/v1/mcp"},
	}
	tokReq := httptest.NewRequest("POST", "https://192.0.2.10/oauth/token", strings.NewReader(form.Encode()))
	tokReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	tokRec := httptest.NewRecorder()
	h.ServeHTTP(tokRec, tokReq)
	if tokRec.Code != 200 {
		t.Fatalf("POST /oauth/token = %d %s", tokRec.Code, tokRec.Body.String())
	}
	var tokOut map[string]any
	_ = json.Unmarshal(tokRec.Body.Bytes(), &tokOut)
	accessTok := tokOut["access_token"].(string)
	refreshTok := tokOut["refresh_token"].(string)

	// 8. Resource binding: OAuth access token works on /v1/mcp (tools work), rejected on /v1/branches!
	if resp, _ := send(t, h, "GET", "https://192.0.2.10/v1/branches", nil, bearer(accessTok)); resp.StatusCode != 401 {
		t.Errorf("OAuth token on REST /v1/branches = %d, want 401", resp.StatusCode)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	f.srv.PublicURL = func() string { return "https://192.0.2.10" } // match resource when httptest.NewServer uses 127.0.0.1
	mc := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	cs, err := mc.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint: srv.URL + "/v1/mcp", HTTPClient: &http.Client{Transport: bearerRT{accessTok}}, DisableStandaloneSSE: true, MaxRetries: -1,
	}, nil)
	if err != nil {
		t.Fatalf("MCP connect with OAuth token: %v", err)
	}
	defer cs.Close()
	if out, isErr := callText(t, cs, "list_bases", map[string]any{}); isErr || !strings.Contains(out, "prod") {
		t.Fatalf("MCP list_bases = %v %s", isErr, out)
	}

	// 9. Account -> MCP access lists "OAuth: Claude Code" and revoking kills access & refresh tokens!
	_, myToks := send(t, h, "GET", "https://192.0.2.10/v1/account/tokens", nil, withSession(sessCookie, csrf))
	items := myToks["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["name"] != "OAuth: Claude Code" {
		t.Fatalf("account tokens = %v", items)
	}
	grantID := items[0].(map[string]any)["id"].(string)
	if delResp, _ := send(t, h, "DELETE", "https://192.0.2.10/v1/account/tokens/"+grantID, nil, withSession(sessCookie, csrf)); delResp.StatusCode != 204 {
		t.Fatalf("revoke OAuth grant = %d", delResp.StatusCode)
	}
	if resp, _ := send(t, h, "POST", "https://192.0.2.10/v1/mcp", map[string]any{}, bearer(accessTok)); resp.StatusCode != 401 {
		t.Errorf("revoked access token = %d, want 401", resp.StatusCode)
	}
	refForm := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refreshTok}, "client_id": {clientID}}
	refReq := httptest.NewRequest("POST", "https://192.0.2.10/oauth/token", strings.NewReader(refForm.Encode()))
	refReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	refRec := httptest.NewRecorder()
	h.ServeHTTP(refRec, refReq)
	if refRec.Code != 400 {
		t.Errorf("revoked refresh token = %d, want 400", refRec.Code)
	}

	// 10. Audit events recorded for register, authorize, issue, revoke.
	auditStr := strings.Join(sink.actions(), " ")
	for _, want := range []string{"oauth.client.register", "oauth.authorize", "oauth.token.issue", "oauth.token.revoke"} {
		if !strings.Contains(auditStr, want) {
			t.Errorf("audit missing %q: %s", want, auditStr)
		}
	}
}

type fakeOAuthLoginAuth struct{}

func (fakeOAuthLoginAuth) Authenticate(_ context.Context, c ext.Credentials) (ext.Principal, error) {
	switch c.Username {
	case "u1@example.com":
		return ext.Principal{ID: "user:u1@example.com", Name: "U1", Roles: []string{"developer"}}, nil
	case "u2@example.com":
		return ext.Principal{ID: "user:u2@example.com", Name: "U2", Roles: []string{"developer"}}, nil
	case "blocked@bad.example":
		return ext.Principal{}, errors.New("bad.example is not in an allowed domain")
	case "sso-only@example.com":
		return ext.Principal{}, ext.ErrSSORequired
	}
	return ext.Principal{}, ext.ErrUnauthenticated
}

func TestMCPOAuth_公開URL優先とSeat制限とSSO制限がOAuth経由でも効く(t *testing.T) {
	now := time.Date(2026, 12, 6, 11, 0, 0, 0, time.UTC)
	f, fs, _, _, _ := oauthFixture(t, func() time.Time { return now })

	// 1. PublicURL overrides Host header (reverse proxy scenario).
	f.srv.PublicURL = func() string { return "https://mcp.corp.example.com" }
	h := f.srv.Handler(false)
	_, prm := send(t, h, "GET", "https://internal-proxy-target/.well-known/oauth-protected-resource/v1/mcp", nil, nil)
	if prm["resource"] != "https://mcp.corp.example.com/v1/mcp" {
		t.Fatalf("PublicURL resource = %v", prm)
	}
	_, asm := send(t, h, "GET", "https://internal-proxy-target/.well-known/oauth-authorization-server", nil, nil)
	if asm["issuer"] != "https://mcp.corp.example.com" {
		t.Fatalf("PublicURL issuer = %v", asm)
	}

	// 2. Seat limit: Free plan (limit 1 for test) allows user1, rejects user2 during OAuth consent login.
	seatsSvc := &seats.Service{
		Store: fs,
		Clock: func() time.Time { return now },
		Paid:  func(context.Context) bool { return true },
		Limit: func(context.Context) int { return 1 },
	}
	f.srv.Seats = seatsSvc
	_ = fs.InsertUser(context.Background(), domain.User{ID: "user:u1@example.com", Email: "u1@example.com", Name: "U1", Hash: []byte("pw")})
	_ = fs.InsertUser(context.Background(), domain.User{ID: "user:u2@example.com", Email: "u2@example.com", Name: "U2", Hash: []byte("pw")})
	f.srv.Ext.Authenticator = fakeOAuthLoginAuth{}

	// u1 logs in -> counted in seats (1/1).
	resp1, _ := send(t, h, "POST", "https://mcp.corp.example.com/v1/auth/login", map[string]any{"username": "u1@example.com", "password": "x"}, nil)
	if resp1.StatusCode != 200 {
		t.Fatalf("u1 login = %d", resp1.StatusCode)
	}
	if usage, _ := seatsSvc.Usage(context.Background()); usage.Used != 1 {
		t.Fatalf("seats used = %d, want 1", usage.Used)
	}
	// u2 logs in -> refused 403 seat_limit.
	resp2, body2 := send(t, h, "POST", "https://mcp.corp.example.com/v1/auth/login", map[string]any{"username": "u2@example.com", "password": "x"}, nil)
	if resp2.StatusCode != 403 || errCode(body2) != "seat_limit" {
		t.Fatalf("u2 login = %d %v, want 403 seat_limit", resp2.StatusCode, body2)
	}
	// sso_only -> 401 sso_required.
	resp3, body3 := send(t, h, "POST", "https://mcp.corp.example.com/v1/auth/login", map[string]any{"username": "sso-only@example.com", "password": "x"}, nil)
	if resp3.StatusCode != 401 || errCode(body3) != "sso_required" {
		t.Fatalf("sso_only login = %d %v, want 401 sso_required", resp3.StatusCode, body3)
	}
}

func TestMCPOAuth_不正リクエストと拒否と取り消しと再利用検知とポート検証を網羅する(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	f, fs, _, _, sink := oauthFixture(t, func() time.Time { return now })
	f.srv.ConsolePort = 7080
	f.srv.LocalAddrs = httpapi.LocalInterfaceAddrs()
	if len(f.srv.LocalAddrs) == 0 {
		t.Error("expected at least one local interface addr")
	}
	// Cluster peer allowed for multi-node OAuth resource check.
	f.srv.Cluster = &fakeCluster{
		status: httpapi.ClusterStatus{
			Nodes: []httpapi.NodeStatus{
				{Name: "node1", Host: "192.0.2.10", Address: "192.0.2.10:7081"},
				{Name: "node2", Host: "192.0.2.11", Address: "192.0.2.11:7081"},
			},
		},
	}
	h := f.srv.Handler(false)

	// ConsolePort mismatch rejected; matching port accepted.
	if resp, _ := send(t, h, "GET", "https://192.0.2.10:9999/.well-known/oauth-authorization-server", nil, nil); resp.StatusCode != 400 {
		t.Errorf("wrong port = %d, want 400", resp.StatusCode)
	}
	if resp, _ := send(t, h, "GET", "https://192.0.2.10:7080/.well-known/oauth-authorization-server", nil, nil); resp.StatusCode != 200 {
		t.Errorf("matching port = %d, want 200", resp.StatusCode)
	}
	// Security headers include frame-ancestors 'none'.
	if csp := respHeader(t, h, "GET", "https://192.0.2.10:7080/.well-known/oauth-protected-resource", "Content-Security-Policy"); !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Errorf("CSP = %q", csp)
	}
	// Malformed Host headers rejected.
	for _, bad := range []string{"https://bad@host:7080/.well-known/oauth-authorization-server", "https://192.0.2.10:99999/.well-known/oauth-authorization-server"} {
		req := httptest.NewRequest("GET", bad, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 400 {
			t.Errorf("%q = %d, want 400", bad, rec.Code)
		}
	}

	// Register bad JSON & bad redirect_uri & rate limit.
	reqBadJSON := httptest.NewRequest("POST", "https://192.0.2.10:7080/oauth/register", strings.NewReader("{"))
	recBadJSON := httptest.NewRecorder()
	h.ServeHTTP(recBadJSON, reqBadJSON)
	if recBadJSON.Code != 400 {
		t.Errorf("bad JSON register = %d", recBadJSON.Code)
	}
	if resp, _ := send(t, h, "POST", "https://192.0.2.10:7080/oauth/register", map[string]any{"redirect_uris": []string{"http://evil.example/cb"}}, nil); resp.StatusCode != 400 {
		t.Errorf("bad redirect register = %d", resp.StatusCode)
	}

	// Valid registration.
	regResp, regBody := send(t, h, "POST", "https://192.0.2.10:7080/oauth/register", map[string]any{
		"client_name":   "Test Client",
		"redirect_uris": []string{"http://127.0.0.1:54322/cb"},
	}, nil)
	if regResp.StatusCode != 201 {
		t.Fatalf("register = %d", regResp.StatusCode)
	}
	cid := regBody["client_id"].(string)

	// Authorize: invalid client_id or redirect_uri never redirects (400).
	for _, badAuth := range []string{
		"https://192.0.2.10:7080/oauth/authorize?client_id=unknown&redirect_uri=http://127.0.0.1:54322/cb",
		"https://192.0.2.10:7080/oauth/authorize?client_id=" + cid + "&redirect_uri=http://127.0.0.1:1/other",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", badAuth, nil))
		if rec.Code != 400 {
			t.Errorf("%s -> %d, want 400", badAuth, rec.Code)
		}
	}
	// Authorize: bad response_type, PKCE, scope, resource -> redirects to registered redirect_uri with error + iss.
	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	ch := pkceS256(verifier)
	errParams := []url.Values{
		{"response_type": {"token"}, "client_id": {cid}, "redirect_uri": {"http://127.0.0.1:54322/cb"}, "state": {"s1"}},
		{"response_type": {"code"}, "client_id": {cid}, "redirect_uri": {"http://127.0.0.1:54322/cb"}, "code_challenge_method": {"plain"}, "code_challenge": {verifier}, "state": {"s1"}},
		{"response_type": {"code"}, "client_id": {cid}, "redirect_uri": {"http://127.0.0.1:54322/cb"}, "code_challenge_method": {"S256"}, "code_challenge": {ch}, "scope": {"full"}, "state": {"s1"}},
		{"response_type": {"code"}, "client_id": {cid}, "redirect_uri": {"http://127.0.0.1:54322/cb"}, "code_challenge_method": {"S256"}, "code_challenge": {ch}, "resource": {"https://192.0.2.10:7080/v1/branches"}, "state": {"s1"}},
	}
	for _, q := range errParams {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "https://192.0.2.10:7080/oauth/authorize?"+q.Encode(), nil))
		if rec.Code != http.StatusFound || !strings.HasPrefix(rec.Header().Get("Location"), "http://127.0.0.1:54322/cb?") {
			t.Errorf("%v -> %d %q", q, rec.Code, rec.Header().Get("Location"))
		}
	}

	// Valid authorize -> consent deny & approve flows.
	startFlow := func() (string, *http.Cookie) {
		q := url.Values{
			"response_type":         {"code"},
			"client_id":             {cid},
			"redirect_uri":          {"http://127.0.0.1:54322/cb"},
			"code_challenge_method": {"S256"},
			"code_challenge":        {ch},
			"state":                 {"s2"},
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "https://192.0.2.10:7080/oauth/authorize?"+q.Encode(), nil))
		loc, _ := url.Parse(rec.Header().Get("Location"))
		fid := loc.Query().Get("flow")
		for _, c := range rec.Result().Cookies() {
			if c.Name == "dbb_oauth_"+fid {
				return fid, c
			}
		}
		t.Fatal("missing flow cookie")
		return "", nil
	}
	sessCookie, csrf := login(t, f)
	fidDeny, cookieDeny := startFlow()
	withDeny := func(r *http.Request) { withSession(sessCookie, csrf)(r); r.AddCookie(cookieDeny) }

	// Consent rejects bearer tokens and missing CSRF.
	if resp, _ := send(t, h, "GET", "https://192.0.2.10:7080/v1/oauth/consent?flow="+fidDeny, nil, bearer("t-branches")); resp.StatusCode != 401 {
		t.Errorf("bearer consent = %d", resp.StatusCode)
	}
	if resp, _ := send(t, h, "POST", "https://192.0.2.10:7080/v1/oauth/consent", map[string]any{"flow": fidDeny, "decision": "deny"}, withSession(sessCookie, "")); resp.StatusCode != 403 {
		t.Errorf("missing CSRF = %d", resp.StatusCode)
	}
	// Bad flow cookie & bad decision.
	if resp, _ := send(t, h, "GET", "https://192.0.2.10:7080/v1/oauth/consent?flow=missing", nil, withSession(sessCookie, csrf)); resp.StatusCode != 400 {
		t.Errorf("missing flow = %d", resp.StatusCode)
	}
	if resp, _ := send(t, h, "POST", "https://192.0.2.10:7080/v1/oauth/consent", map[string]any{"flow": fidDeny, "decision": "maybe"}, withDeny); resp.StatusCode != 400 {
		t.Errorf("bad decision = %d", resp.StatusCode)
	}
	// Deny returns redirect_to with access_denied.
	dResp, dBody := send(t, h, "POST", "https://192.0.2.10:7080/v1/oauth/consent", map[string]any{"flow": fidDeny, "decision": "deny"}, withDeny)
	if dResp.StatusCode != 200 || !strings.Contains(dBody["redirect_to"].(string), "error=access_denied") {
		t.Fatalf("deny = %d %v", dResp.StatusCode, dBody)
	}

	// Approve and test Token exchange, Refresh, Reuse Detection, Revoke, and Cross-Node resource.
	fidOK, cookieOK := startFlow()
	withOK := func(r *http.Request) { withSession(sessCookie, csrf)(r); r.AddCookie(cookieOK) }
	_, aBody := send(t, h, "POST", "https://192.0.2.10:7080/v1/oauth/consent", map[string]any{"flow": fidOK, "decision": "approve"}, withOK)
	cb, _ := url.Parse(aBody["redirect_to"].(string))
	code := cb.Query().Get("code")

	postToken := func(v url.Values) (int, map[string]any) {
		req := httptest.NewRequest("POST", "https://192.0.2.10:7080/oauth/token", strings.NewReader(v.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	// Unsupported grant_type & invalid_target.
	if st, out := postToken(url.Values{"grant_type": {"client_credentials"}}); st != 400 || out["error"] != "unsupported_grant_type" {
		t.Errorf("bad grant_type = %d %v", st, out)
	}
	if st, out := postToken(url.Values{"grant_type": {"authorization_code"}, "resource": {"https://other/v1/mcp"}}); st != 400 || out["error"] != "invalid_target" {
		t.Errorf("bad resource = %d %v", st, out)
	}
	// Exchange code -> pair1.
	st, p1 := postToken(url.Values{
		"grant_type": {"authorization_code"}, "code": {code},
		"redirect_uri": {"http://127.0.0.1:54322/cb"}, "client_id": {cid}, "code_verifier": {verifier},
	})
	if st != 200 {
		t.Fatalf("exchange = %d %v", st, p1)
	}
	at1 := p1["access_token"].(string)
	rt1 := p1["refresh_token"].(string)

	// Cross-node usage: token issued for node1 (192.0.2.10:7080) accepted on node2 (192.0.2.11:7080) at /v1/mcp!
	if resp, _ := send(t, h, "POST", "https://192.0.2.11:7080/v1/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-03-26", "clientInfo": map[string]any{"name": "t", "version": "1"}}}, bearer(at1)); resp.StatusCode == 401 {
		t.Errorf("cross-node MCP /v1/mcp got 401")
	}

	// Refresh rotation rt1 -> rt2, grace retry, late reuse kills family.
	now = now.Add(5 * time.Minute)
	st, p2 := postToken(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {rt1}, "client_id": {cid}})
	if st != 200 {
		t.Fatalf("refresh = %d %v", st, p2)
	}
	rt2 := p2["refresh_token"].(string)
	now = now.Add(10 * time.Second)
	if st, _ := postToken(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {rt1}, "client_id": {cid}}); st != 400 {
		t.Errorf("grace replay = %d", st)
	}
	now = now.Add(30 * time.Second)
	if st, _ := postToken(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {rt1}, "client_id": {cid}}); st != 400 {
		t.Errorf("late reuse = %d", st)
	}
	if !strings.Contains(strings.Join(sink.actions(), " "), "oauth.token.reuse") {
		t.Errorf("missing oauth.token.reuse audit: %v", sink.actions())
	}
	if st, _ := postToken(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {rt2}, "client_id": {cid}}); st != 400 {
		t.Errorf("rt2 survived reuse = %d", st)
	}

	// Re-issue and test POST /oauth/revoke.
	fid2, cookie2 := startFlow()
	_, aBody2 := send(t, h, "POST", "https://192.0.2.10:7080/v1/oauth/consent", map[string]any{"flow": fid2, "decision": "approve"}, func(r *http.Request) {
		withSession(sessCookie, csrf)(r)
		r.AddCookie(cookie2)
	})
	cb2, _ := url.Parse(aBody2["redirect_to"].(string))
	_, p3 := postToken(url.Values{
		"grant_type": {"authorization_code"}, "code": {cb2.Query().Get("code")},
		"redirect_uri": {"http://127.0.0.1:54322/cb"}, "client_id": {cid}, "code_verifier": {verifier},
	})
	revReq := httptest.NewRequest("POST", "https://192.0.2.10:7080/oauth/revoke", strings.NewReader(url.Values{"token": {p3["access_token"].(string)}}.Encode()))
	revReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	revRec := httptest.NewRecorder()
	h.ServeHTTP(revRec, revReq)
	if revRec.Code != 200 {
		t.Fatalf("POST /oauth/revoke = %d", revRec.Code)
	}
	if resp, _ := send(t, h, "POST", "https://192.0.2.10:7080/v1/mcp", map[string]any{}, bearer(p3["access_token"].(string))); resp.StatusCode != 401 {
		t.Errorf("revoked access token = %d", resp.StatusCode)
	}

	// User disabled/deleted revokes OAuth grants too.
	_ = fs.InsertUser(context.Background(), domain.User{ID: "user:temp@example.com", Email: "temp@example.com", Name: "Temp", Hash: []byte("pw")})
	_ = fs.PutOAuthGrant(context.Background(), domain.OAuthGrant{ID: "oa_temp", ClientID: cid, ClientName: "Temp", Owner: "user:temp@example.com", CreatedAt: now, UpdatedAt: now, AccessHash: "x", AccessExpiresAt: now.Add(time.Hour), RefreshHash: "y", RefreshExpiresAt: now.Add(time.Hour)})
	if resp, _ := send(t, h, "DELETE", "https://192.0.2.10:7080/v1/users/user:temp@example.com", nil, withSession(sessCookie, csrf)); resp.StatusCode != 204 {
		t.Fatalf("delete user = %d", resp.StatusCode)
	}
	if _, err := fs.GetOAuthGrant(context.Background(), "oa_temp"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("grant survived user delete: %v", err)
	}

	// Rate limit on /oauth/register (20/hour).
	for i := 0; i < 20; i++ {
		send(t, h, "POST", "https://192.0.2.10:7080/oauth/register", map[string]any{"redirect_uris": []string{"https://ok.example/cb"}}, nil)
	}
	if resp, _ := send(t, h, "POST", "https://192.0.2.10:7080/oauth/register", map[string]any{"redirect_uris": []string{"https://ok.example/cb"}}, nil); resp.StatusCode != 429 {
		t.Errorf("DCR rate limit = %d, want 429", resp.StatusCode)
	}

	// When OAuth is nil -> 503 on discovery/oauth endpoints.
	f.srv.OAuth = nil
	for _, ep := range []struct{ m, p string }{
		{"GET", "https://192.0.2.10:7080/.well-known/oauth-protected-resource"},
		{"GET", "https://192.0.2.10:7080/.well-known/oauth-authorization-server"},
		{"POST", "https://192.0.2.10:7080/oauth/register"},
		{"GET", "https://192.0.2.10:7080/oauth/authorize"},
		{"POST", "https://192.0.2.10:7080/oauth/token"},
		{"POST", "https://192.0.2.10:7080/oauth/revoke"},
		{"GET", "https://192.0.2.10:7080/v1/oauth/consent"},
		{"POST", "https://192.0.2.10:7080/v1/oauth/consent"},
	} {
		resp, _ := send(t, h, ep.m, ep.p, map[string]any{}, withSession(sessCookie, csrf))
		if resp.StatusCode != 503 {
			t.Errorf("%s %s with OAuth=nil -> %d, want 503", ep.m, ep.p, resp.StatusCode)
		}
	}
}

func respHeader(t *testing.T, h http.Handler, method, target, key string) string {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, target, nil))
	return rec.Header().Get(key)
}

func TestMCPOAuth_エラー系と境界値とトークン無効化を網羅する(t *testing.T) {
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	f, fs, _, _, _ := oauthFixture(t, func() time.Time { return now })
	f.srv.Auth.Clock = func() time.Time { return now }
	f.srv.Host = "192.0.2.10"
	f.srv.ConsolePort = 7080
	f.srv.LocalAddrs = httpapi.LocalInterfaceAddrs()
	h := f.srv.Handler(false)

	// Host validation edge cases.
	for _, badHost := range []string{"", strings.Repeat("a", 256), "bad/host:7080", "192.0.2.10:0", "192.0.2.10:99999", "192.0.2.10:9999", "evil.example:7080", "user@192.0.2.10:7080"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/.well-known/oauth-protected-resource", nil)
		req.Host = badHost
		h.ServeHTTP(rec, req)
		if rec.Code != 400 {
			t.Errorf("host %q -> %d, want 400", badHost, rec.Code)
		}
	}
	for _, ep := range []struct{ m, p string }{
		{"GET", "/.well-known/oauth-authorization-server"},
		{"POST", "/oauth/register"},
		{"GET", "/oauth/authorize"},
		{"POST", "/oauth/token"},
		{"POST", "/oauth/revoke"},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(ep.m, ep.p, nil)
		req.Host = "evil.example:7080"
		h.ServeHTTP(rec, req)
		if rec.Code != 400 {
			t.Errorf("%s %s bad host -> %d, want 400", ep.m, ep.p, rec.Code)
		}
	}

	// Register malformed JSON + client registration + TooManyClients via direct store fill.
	if resp, _ := send(t, h, "POST", "https://192.0.2.10:7080/oauth/register", "not-json", nil); resp.StatusCode != 400 {
		t.Errorf("register bad json = %d", resp.StatusCode)
	}
	_, reg := send(t, h, "POST", "https://192.0.2.10:7080/oauth/register", map[string]any{
		"client_name": "Edge Client", "redirect_uris": []string{"http://127.0.0.1:55555/cb"},
	}, nil)
	cid := reg["client_id"].(string)

	// Authorize parameter & redirect error branches.
	if st := respCode(t, h, "GET", "https://192.0.2.10:7080/oauth/authorize?client_id=unknown"); st != 400 {
		t.Errorf("unknown client_id = %d", st)
	}
	if st := respCode(t, h, "GET", "https://192.0.2.10:7080/oauth/authorize?client_id="+cid+"&redirect_uri=http://127.0.0.1:1/other"); st != 400 {
		t.Errorf("unregistered redirect_uri = %d", st)
	}
	for _, q := range []string{
		"response_type=token",
		"response_type=code&code_challenge_method=plain&code_challenge=" + pkceS256("v"),
		"response_type=code&code_challenge_method=S256&code_challenge=abc&scope=full",
		"response_type=code&code_challenge_method=S256&code_challenge=" + pkceS256("v123456789012345678901234567890123456789012") + "&resource=https://192.0.2.10:7080/other",
	} {
		loc := respHeader(t, h, "GET", "https://192.0.2.10:7080/oauth/authorize?client_id="+cid+"&redirect_uri="+url.QueryEscape("http://127.0.0.1:55555/cb")+"&"+q, "Location")
		if !strings.Contains(loc, "error=") {
			t.Errorf("authorize query %q gave Location=%q", q, loc)
		}
	}

	// Start a valid authorize flow, inspect flow cookie tampering/expiry and consent errors.
	verifier := "edge-verifier-0123456789012345678901234567890123456789"
	authRec := httptest.NewRecorder()
	h.ServeHTTP(authRec, httptest.NewRequest("GET", "https://192.0.2.10:7080/oauth/authorize?"+(url.Values{
		"response_type": {"code"}, "client_id": {cid}, "redirect_uri": {"http://127.0.0.1:55555/cb"},
		"code_challenge": {pkceS256(verifier)}, "code_challenge_method": {"S256"}, "state": {"st1"},
	}).Encode(), nil))
	flowLoc, _ := url.Parse(authRec.Header().Get("Location"))
	fid := flowLoc.Query().Get("flow")
	flowCookie := authRec.Result().Cookies()[0]

	sessCookie, csrf := login(t, f)
	if resp, _ := send(t, h, "GET", "https://192.0.2.10:7080/v1/oauth/consent?flow=", nil, withSession(sessCookie, csrf)); resp.StatusCode != 400 {
		t.Errorf("missing flow = %d", resp.StatusCode)
	}
	if resp, _ := send(t, h, "GET", "https://192.0.2.10:7080/v1/oauth/consent?flow="+fid, nil, func(r *http.Request) {
		withSession(sessCookie, csrf)(r)
		r.AddCookie(&http.Cookie{Name: flowCookie.Name, Value: "!!!"})
	}); resp.StatusCode != 400 {
		t.Errorf("bad base64 flow cookie = %d", resp.StatusCode)
	}
	if resp, _ := send(t, h, "GET", "https://192.0.2.10:7080/v1/oauth/consent?flow="+fid, nil, func(r *http.Request) {
		withSession(sessCookie, csrf)(r)
		r.AddCookie(&http.Cookie{Name: flowCookie.Name, Value: base64.RawURLEncoding.EncodeToString([]byte("short"))})
	}); resp.StatusCode != 400 {
		t.Errorf("short flow cookie = %d", resp.StatusCode)
	}
	if resp, _ := send(t, h, "GET", "https://192.0.2.10:7080/v1/oauth/consent?flow="+fid, nil, func(r *http.Request) {
		withSession(sessCookie, csrf)(r)
		r.AddCookie(&http.Cookie{Name: flowCookie.Name, Value: base64.RawURLEncoding.EncodeToString(make([]byte, 48))})
	}); resp.StatusCode != 400 {
		t.Errorf("tampered gcm flow cookie = %d", resp.StatusCode)
	}
	if resp, _ := send(t, h, "POST", "https://192.0.2.10:7080/v1/oauth/consent", map[string]any{"flow": fid, "decision": "maybe"}, withSession(sessCookie, csrf)); resp.StatusCode != 400 {
		t.Errorf("bad consent decision = %d", resp.StatusCode)
	}
	if resp, _ := send(t, h, "POST", "https://192.0.2.10:7080/v1/oauth/consent", "bad-json", withSession(sessCookie, csrf)); resp.StatusCode != 400 {
		t.Errorf("bad consent json = %d", resp.StatusCode)
	}
	if resp, _ := send(t, h, "POST", "https://192.0.2.10:7080/v1/oauth/consent", map[string]any{"flow": "missing", "decision": "approve"}, withSession(sessCookie, csrf)); resp.StatusCode != 400 {
		t.Errorf("missing consent cookie = %d", resp.StatusCode)
	}

	// Token endpoint error cases + revoke + non-existent token + owner disabled on exchange/refresh.
	postForm := func(v url.Values) (int, map[string]any) {
		req := httptest.NewRequest("POST", "https://192.0.2.10:7080/oauth/token", strings.NewReader(v.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	if st, out := postForm(url.Values{"grant_type": {"password"}}); st != 400 || out["error"] != "unsupported_grant_type" {
		t.Errorf("unsupported_grant_type = %d %v", st, out)
	}
	if st, out := postForm(url.Values{"grant_type": {"authorization_code"}, "client_id": {"unknown"}, "code": {"x"}, "redirect_uri": {"http://127.0.0.1:55555/cb"}, "code_verifier": {verifier}}); st != 400 || out["error"] != "invalid_grant" {
		t.Errorf("unknown client token = %d %v", st, out)
	}
	// Disabled user gets rejected on ExchangeCode & Refresh!
	if resp, _ := send(t, h, "POST", "https://192.0.2.10:7080/v1/users", map[string]any{
		"email": "bob@example.com", "name": "Bob", "password": "bob-secret-password-123",
	}, withSession(sessCookie, csrf)); resp.StatusCode != 201 {
		t.Fatalf("create bob = %d", resp.StatusCode)
	}
	bobSess, bobBody, bobStatus := loginReq(t, h, "bob@example.com", "bob-secret-password-123")
	if bobStatus != 200 {
		t.Fatalf("login bob = %d", bobStatus)
	}
	bobCSRF, _ := bobBody["csrf_token"].(string)
	_, bobApprove := send(t, h, "POST", "https://192.0.2.10:7080/v1/oauth/consent", map[string]any{"flow": fid, "decision": "approve"}, func(r *http.Request) {
		withSession(bobSess, bobCSRF)(r)
		r.AddCookie(flowCookie)
	})
	cbBob, _ := url.Parse(bobApprove["redirect_to"].(string))
	bobCode := cbBob.Query().Get("code")
	bobUser, err := fs.GetUser(context.Background(), "user:bob@example.com")
	if err != nil {
		t.Fatal(err)
	}
	bobUser.Disabled = true
	_ = fs.PutUser(context.Background(), bobUser)
	if st, out := postForm(url.Values{"grant_type": {"authorization_code"}, "code": {bobCode}, "client_id": {cid}, "redirect_uri": {"http://127.0.0.1:55555/cb"}, "code_verifier": {verifier}}); st != 400 || out["error"] != "invalid_grant" {
		t.Errorf("disabled user ExchangeCode = %d %v", st, out)
	}

	// Revoke missing token -> 400; unknown token -> 200.
	revEmpty := httptest.NewRequest("POST", "https://192.0.2.10:7080/oauth/revoke", strings.NewReader(""))
	revEmpty.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recEmpty := httptest.NewRecorder()
	h.ServeHTTP(recEmpty, revEmpty)
	if recEmpty.Code != 400 {
		t.Errorf("revoke empty token = %d", recEmpty.Code)
	}
	revUnk := httptest.NewRequest("POST", "https://192.0.2.10:7080/oauth/revoke", strings.NewReader("token=dbb_oa_unknown"))
	revUnk.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recUnk := httptest.NewRecorder()
	h.ServeHTTP(recUnk, revUnk)
	if recUnk.Code != 200 {
		t.Errorf("revoke unknown token = %d", recUnk.Code)
	}

	// Account token revoke for unknown id -> 404.
	if resp, _ := send(t, h, "DELETE", "https://192.0.2.10:7080/v1/account/tokens/oa_missing", nil, withSession(sessCookie, csrf)); resp.StatusCode != 404 {
		t.Errorf("delete missing oa grant = %d", resp.StatusCode)
	}

	// OAuth access token cannot call REST routes other than /v1/mcp, and respects resource check.
	code2, _, err := f.srv.OAuth.IssueCode(context.Background(), oauth.IssueCodeInput{
		Principal: ext.Principal{ID: "admin", Roles: []string{"admin"}}, ClientID: cid, RedirectURI: "http://127.0.0.1:55555/cb",
		CodeChallenge: pkceS256(verifier), Scope: domain.ScopeBranches, Resource: "https://192.0.2.10:7080/v1/mcp",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, tokRes := postForm(url.Values{"grant_type": {"authorization_code"}, "code": {code2}, "client_id": {cid}, "redirect_uri": {"http://127.0.0.1:55555/cb"}, "code_verifier": {verifier}})
	at := tokRes["access_token"].(string)
	rt := tokRes["refresh_token"].(string)
	if resp, _ := send(t, h, "GET", "https://192.0.2.10:7080/v1/branches", nil, bearer(at)); resp.StatusCode != 401 {
		t.Errorf("oauth token on /v1/branches = %d, want 401", resp.StatusCode)
	}
	// Disabled user on refresh (create non-admin enabled -> refresh after disable).
	bobUser.Disabled = false
	_ = fs.PutUser(context.Background(), bobUser)
	code3, _, err := f.srv.OAuth.IssueCode(context.Background(), oauth.IssueCodeInput{
		Principal: ext.Principal{ID: "user:bob@example.com", Name: "Bob"}, ClientID: cid, RedirectURI: "http://127.0.0.1:55555/cb",
		CodeChallenge: pkceS256(verifier), Scope: domain.ScopeBranches, Resource: "https://192.0.2.10:7080/v1/mcp",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, bobPair := postForm(url.Values{"grant_type": {"authorization_code"}, "code": {code3}, "client_id": {cid}, "redirect_uri": {"http://127.0.0.1:55555/cb"}, "code_verifier": {verifier}})
	bobUser.Disabled = true
	_ = fs.PutUser(context.Background(), bobUser)
	if st, out := postForm(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {bobPair["refresh_token"].(string)}, "client_id": {cid}}); st != 400 || out["error"] != "invalid_grant" {
		t.Errorf("disabled user refresh = %d %v", st, out)
	}
	// Revoke via account tokens DELETE works, and listMyTokens tolerates missing client/grants; PATCH disable revokes grants.
	_ = rt
	bobUser.Disabled = false
	_ = fs.PutUser(context.Background(), bobUser)
	_ = fs.PutOAuthGrant(context.Background(), domain.OAuthGrant{ID: "oa_patch_dis", ClientID: cid, ClientName: "C", Owner: "user:bob@example.com", CreatedAt: now, UpdatedAt: now, AccessHash: "h1", AccessExpiresAt: now.Add(time.Hour), RefreshHash: "r1", RefreshExpiresAt: now.Add(time.Hour)})
	if resp, _ := send(t, h, "PATCH", "https://192.0.2.10:7080/v1/users/user:bob@example.com", map[string]any{"disabled": true}, withSession(sessCookie, csrf)); resp.StatusCode != 200 {
		t.Errorf("patch disable = %d", resp.StatusCode)
	}
	if _, err := fs.GetOAuthGrant(context.Background(), "oa_patch_dis"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("patch disable did not revoke oauth grant: %v", err)
	}

	// Account tokens listing (multiple grants + tokens + missing client) + ext user delete revokes grants.
	_ = fs.PutOAuthGrant(context.Background(), domain.OAuthGrant{ID: "oa_list_1", ClientID: cid, ClientName: "Z Client", Owner: "admin", CreatedAt: now.Add(-2 * time.Minute), UpdatedAt: now, AccessHash: "lh1", AccessExpiresAt: now.Add(time.Hour), RefreshHash: "lr1", RefreshExpiresAt: now.Add(time.Hour)})
	_ = fs.PutOAuthGrant(context.Background(), domain.OAuthGrant{ID: "oa_list_2", ClientID: cid, ClientName: "A Client", Owner: "admin", CreatedAt: now.Add(-time.Minute), UpdatedAt: now, AccessHash: "lh2", AccessExpiresAt: now.Add(time.Hour), RefreshHash: "lr2", RefreshExpiresAt: now.Add(time.Hour)})
	if resp, listBody := send(t, h, "GET", "https://192.0.2.10:7080/v1/account/tokens", nil, withSession(sessCookie, csrf)); resp.StatusCode != 200 || len(listBody["items"].([]any)) < 2 {
		t.Errorf("listMyTokens = %d %v", resp.StatusCode, listBody)
	}
	// Resource mismatch without Cluster rejects access token cleanly.
	codeMismatch, _, err := f.srv.OAuth.IssueCode(context.Background(), oauth.IssueCodeInput{
		Principal: ext.Principal{ID: "admin", Roles: []string{"admin"}}, ClientID: cid, RedirectURI: "http://127.0.0.1:55555/cb",
		CodeChallenge: pkceS256(verifier), Scope: domain.ScopeBranches, Resource: "https://other.node:7080/v1/mcp",
	})
	if err != nil {
		t.Fatal(err)
	}
	pairMismatch, _, err := f.srv.OAuth.ExchangeCode(context.Background(), oauth.ExchangeCodeInput{
		Code: codeMismatch, ClientID: cid, RedirectURI: "http://127.0.0.1:55555/cb", CodeVerifier: verifier,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.srv.Cluster = nil
	if resp, _ := send(t, h, "POST", "https://192.0.2.10:7080/v1/mcp", map[string]any{}, bearer(pairMismatch.AccessToken)); resp.StatusCode != 401 {
		t.Errorf("mismatched resource = %d, want 401", resp.StatusCode)
	}
	// External user delete via /v1/ext/auth/users/... revokes OAuth grants too.
	_ = fs.PutOAuthGrant(context.Background(), domain.OAuthGrant{ID: "oa_ext_del", ClientID: cid, ClientName: "Ext", Owner: "user:ext@example.com", Scope: domain.ScopeBranches, CreatedAt: now, UpdatedAt: now, AccessHash: "eh1", AccessExpiresAt: now.Add(time.Hour), RefreshHash: "er1", RefreshExpiresAt: now.Add(time.Hour)})
	f.srv.ExtHandlers = map[string]ext.Handler{"auth": stubExtHandler{status: 204}}
	if resp, _ := send(t, h, "DELETE", "https://192.0.2.10:7080/v1/ext/auth/users/ext@example.com", nil, withSession(sessCookie, csrf)); resp.StatusCode != 204 {
		t.Errorf("ext user delete = %d", resp.StatusCode)
	}
	if _, err := fs.GetOAuthGrant(context.Background(), "oa_ext_del"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("ext user delete did not revoke oauth grant: %v", err)
	}

	// stubOAuth errors on consent, list/revoke my tokens, and authorize sealing without Auth key.
	stub := &stubOAuth{}
	f.srv.OAuth = stub
	stub.err = domain.ErrClusterUpgrading
	if resp, _ := send(t, h, "POST", "https://192.0.2.10:7080/oauth/register", map[string]any{"redirect_uris": []string{"https://a.example/cb"}}, nil); resp.StatusCode != 503 {
		t.Errorf("register upgrading = %d", resp.StatusCode)
	}
	if st, _ := postForm(url.Values{"grant_type": {"authorization_code"}, "code": {"x"}}); st != 503 {
		t.Errorf("token upgrading = %d", st)
	}
	revStub := func(body string) int {
		req := httptest.NewRequest("POST", "https://192.0.2.10:7080/oauth/revoke", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	if st := revStub("token=abc"); st != 503 {
		t.Errorf("revoke upgrading = %d", st)
	}
	stub.err = domain.ErrOAuthTooManyClients
	reqTooMany := httptest.NewRequest("POST", "https://192.0.2.10:7080/oauth/register", strings.NewReader(`{"redirect_uris":["https://a.example/cb"]}`))
	reqTooMany.RemoteAddr = "198.51.100.99:1234"
	recTooMany := httptest.NewRecorder()
	h.ServeHTTP(recTooMany, reqTooMany)
	if recTooMany.Code != 429 {
		t.Errorf("too many clients = %d", recTooMany.Code)
	}
	stub.err = domain.ErrOAuthInvalidClient
	if st, out := postForm(url.Values{"grant_type": {"authorization_code"}, "code": {"x"}}); st != 400 || out["error"] != "invalid_client" {
		t.Errorf("invalid_client = %d %v", st, out)
	}
	stub.err = errors.New("boom")
	if st, _ := postForm(url.Values{"grant_type": {"authorization_code"}, "code": {"x"}}); st != 500 {
		t.Errorf("token 500 = %d", st)
	}
	if st := revStub("token=abc"); st != 500 {
		t.Errorf("revoke 500 = %d", st)
	}
	if resp, _ := send(t, h, "DELETE", "https://192.0.2.10:7080/v1/account/tokens/oa_boom", nil, withSession(sessCookie, csrf)); resp.StatusCode != 500 {
		t.Errorf("revokeMyToken 500 = %d", resp.StatusCode)
	}

	// Token rate limit (120/min).
	for i := 0; i < 120; i++ {
		postForm(url.Values{"grant_type": {"password"}})
	}
	if st, out := postForm(url.Values{"grant_type": {"password"}}); st != 429 || out["error"] != "too_many_requests" {
		t.Errorf("token rate limit = %d %v", st, out)
	}

	// Expired flow cookie -> 400.
	now = now.Add(20 * time.Minute)
	if resp, _ := send(t, h, "GET", "https://192.0.2.10:7080/v1/oauth/consent?flow="+fid, nil, func(r *http.Request) {
		withSession(sessCookie, csrf)(r)
		r.AddCookie(flowCookie)
	}); resp.StatusCode != 400 {
		t.Errorf("expired flow cookie = %d", resp.StatusCode)
	}
	// When Auth has no signing key -> authorize sealOAuthFlow -> 503.
	f2, _, oa2, _, _ := oauthFixture(t, nil)
	c2, _ := oa2.RegisterClient(context.Background(), oauth.RegisterClientInput{RedirectURIs: []string{"http://127.0.0.1:50000/cb"}})
	f2.srv.Auth.Store = &memCreds{}
	if st := respCode(t, f2.srv.Handler(false), "GET", "https://192.0.2.10/oauth/authorize?"+(url.Values{
		"response_type": {"code"}, "client_id": {c2.ID}, "redirect_uri": {"http://127.0.0.1:50000/cb"},
		"code_challenge": {pkceS256(verifier)}, "code_challenge_method": {"S256"},
	}).Encode()); st != 503 {
		t.Errorf("authorize without signing key = %d, want 503", st)
	}
}

type stubExtHandler struct{ status int }

func (s stubExtHandler) Serve(context.Context, ext.Request) (ext.Response, error) {
	return ext.Response{Status: s.status}, nil
}

type stubOAuth struct{ err error }

func (s *stubOAuth) RegisterClient(context.Context, oauth.RegisterClientInput) (domain.OAuthClient, error) {
	return domain.OAuthClient{}, s.err
}
func (s *stubOAuth) GetClient(context.Context, string) (domain.OAuthClient, error) {
	return domain.OAuthClient{}, s.err
}
func (s *stubOAuth) IssueCode(context.Context, oauth.IssueCodeInput) (string, domain.OAuthCode, error) {
	return "", domain.OAuthCode{}, s.err
}
func (s *stubOAuth) ExchangeCode(context.Context, oauth.ExchangeCodeInput) (oauth.TokenPair, domain.OAuthGrant, error) {
	return oauth.TokenPair{}, domain.OAuthGrant{}, s.err
}
func (s *stubOAuth) Refresh(context.Context, oauth.RefreshInput) (oauth.TokenPair, domain.OAuthGrant, error) {
	return oauth.TokenPair{}, domain.OAuthGrant{}, s.err
}
func (s *stubOAuth) AuthenticateAccessToken(context.Context, string) (ext.Principal, domain.OAuthGrant, error) {
	return ext.Principal{}, domain.OAuthGrant{}, s.err
}
func (s *stubOAuth) RevokeToken(context.Context, string) (string, string, bool, error) {
	return "", "", false, s.err
}
func (s *stubOAuth) ListOwnedGrants(context.Context, string) ([]domain.OAuthGrant, error) {
	return nil, s.err
}
func (s *stubOAuth) RevokeOwnedGrant(context.Context, string, string) error { return s.err }
func (s *stubOAuth) RevokeByOwner(context.Context, string) error            { return s.err }

func respCode(t *testing.T, h http.Handler, method, target string) int {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, target, nil))
	return rec.Code
}

func TestOAuth_CLI用のv1リソースでトークンを発行しRESTエンドポイントにアクセスできる(t *testing.T) {
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	f, _, _, _, _ := oauthFixture(t, func() time.Time { return now })
	f.srv.Host = "192.0.2.10"
	f.srv.ConsolePort = 7080
	h := f.srv.Handler(false)

	// 1. Discovery metadata for /v1 resource.
	resp, prm := send(t, h, "GET", "https://192.0.2.10:7080/.well-known/oauth-protected-resource/v1", nil, nil)
	if resp.StatusCode != 200 || prm["resource"] != "https://192.0.2.10:7080/v1" {
		t.Fatalf("v1 PRM = %d %v", resp.StatusCode, prm)
	}

	// 2. Register loopback CLI client.
	resp, reg := send(t, h, "POST", "https://192.0.2.10:7080/oauth/register", map[string]any{
		"client_name":                "db-branch CLI",
		"redirect_uris":              []string{"http://127.0.0.1:54399/callback"},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	}, nil)
	if resp.StatusCode != 201 {
		t.Fatalf("register = %d %v", resp.StatusCode, reg)
	}
	cid := reg["client_id"].(string)

	// 3. Authorize with resource=.../v1 redirects to consent (not invalid_target).
	verifier := "cli-verifier-0123456789012345678901234567890123456789"
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {cid},
		"redirect_uri":          {"http://127.0.0.1:54399/callback"},
		"code_challenge_method": {"S256"},
		"code_challenge":        {pkceS256(verifier)},
		"scope":                 {domain.ScopeBranches},
		"resource":              {"https://192.0.2.10:7080/v1"},
		"state":                 {"s-cli"},
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "https://192.0.2.10:7080/oauth/authorize?"+q.Encode(), nil))
	if rec.Code != 302 || !strings.Contains(rec.Header().Get("Location"), "/oauth/consent?flow=") {
		t.Fatalf("authorize /v1 = %d loc=%q", rec.Code, rec.Header().Get("Location"))
	}

	// 4. Issue code with /v1 resource, exchange via /oauth/token, and call /v1/branches + /v1/tokens.
	code, _, err := f.srv.OAuth.IssueCode(context.Background(), oauth.IssueCodeInput{
		Principal: ext.Principal{ID: "admin", Roles: []string{"admin"}}, ClientID: cid,
		RedirectURI: "http://127.0.0.1:54399/callback", CodeChallenge: pkceS256(verifier),
		Scope: domain.ScopeBranches, Resource: "https://192.0.2.10:7080/v1",
	})
	if err != nil {
		t.Fatal(err)
	}
	postForm := func(form url.Values) (int, map[string]any) {
		req := httptest.NewRequest("POST", "https://192.0.2.10:7080/oauth/token", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	st, tokOut := postForm(url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "client_id": {cid},
		"redirect_uri": {"http://127.0.0.1:54399/callback"}, "code_verifier": {verifier},
		"resource": {"https://192.0.2.10:7080/v1"},
	})
	if st != 200 {
		t.Fatalf("token exchange /v1 = %d %v", st, tokOut)
	}
	at := tokOut["access_token"].(string)
	if resp, _ := send(t, h, "GET", "https://192.0.2.10:7080/v1/branches", nil, bearer(at)); resp.StatusCode != 200 {
		t.Errorf("CLI OAuth token on /v1/branches = %d, want 200", resp.StatusCode)
	}
	// Strict RFC 8707 separation: /v1 CLI token cannot access /v1/mcp.
	if resp, _ := send(t, h, "POST", "https://192.0.2.10:7080/v1/mcp", map[string]any{}, bearer(at)); resp.StatusCode != 401 {
		t.Errorf("CLI /v1 token on /v1/mcp = %d, want 401", resp.StatusCode)
	}
	// Scope whitelist still blocks admin-only /v1/tokens even on /v1 resource.
	if resp, _ := send(t, h, "GET", "https://192.0.2.10:7080/v1/tokens", nil, bearer(at)); resp.StatusCode != 403 {
		t.Errorf("CLI OAuth token on /v1/tokens = %d, want 403", resp.StatusCode)
	}
	st, refOut := postForm(url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {tokOut["refresh_token"].(string)},
		"client_id": {cid}, "resource": {"https://192.0.2.10:7080/v1"},
	})
	if st != 200 || refOut["access_token"] == "" {
		t.Fatalf("refresh /v1 = %d %v", st, refOut)
	}
	// Cross-node cluster /v1 grant accepted on peer node without PublicURL, and /v1/mcp grant rejected on /v1/branches.
	peerCode, _, err := f.srv.OAuth.IssueCode(context.Background(), oauth.IssueCodeInput{
		Principal: ext.Principal{ID: "admin", Roles: []string{"admin"}}, ClientID: cid,
		RedirectURI: "http://127.0.0.1:54399/callback", CodeChallenge: pkceS256(verifier),
		Scope: domain.ScopeBranches, Resource: "https://127.0.0.1:7080/v1",
	})
	if err != nil {
		t.Fatal(err)
	}
	peerPair, _, err := f.srv.OAuth.ExchangeCode(context.Background(), oauth.ExchangeCodeInput{
		Code: peerCode, ClientID: cid, RedirectURI: "http://127.0.0.1:54399/callback", CodeVerifier: verifier,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.srv.Cluster = &fakeCluster{}
	if resp, _ := send(t, h, "GET", "https://192.0.2.10:7080/v1/branches", nil, bearer(peerPair.AccessToken)); resp.StatusCode != 200 {
		t.Errorf("cluster peer /v1 token = %d, want 200", resp.StatusCode)
	}
	// Wrong path for /v1/mcp grant in cluster mode still denied.
	mcpCode, _, _ := f.srv.OAuth.IssueCode(context.Background(), oauth.IssueCodeInput{
		Principal: ext.Principal{ID: "admin", Roles: []string{"admin"}}, ClientID: cid,
		RedirectURI: "http://127.0.0.1:54399/callback", CodeChallenge: pkceS256(verifier),
		Scope: domain.ScopeBranches, Resource: "https://127.0.0.1:7080/v1/mcp",
	})
	mcpPair, _, _ := f.srv.OAuth.ExchangeCode(context.Background(), oauth.ExchangeCodeInput{
		Code: mcpCode, ClientID: cid, RedirectURI: "http://127.0.0.1:54399/callback", CodeVerifier: verifier,
	})
	if resp, _ := send(t, h, "GET", "https://192.0.2.10:7080/v1/branches", nil, bearer(mcpPair.AccessToken)); resp.StatusCode != 401 {
		t.Errorf("cluster peer /v1/mcp token on /v1/branches = %d, want 401", resp.StatusCode)
	}
}
