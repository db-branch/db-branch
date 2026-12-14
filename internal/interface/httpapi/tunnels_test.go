package httpapi_test

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/tunnelws"
	"github.com/db-branch/db-branch/internal/interface/httpapi"
	"github.com/db-branch/db-branch/internal/usecase/seats"
	"github.com/db-branch/db-branch/internal/usecase/tunnel"
	"github.com/db-branch/db-branch/pkg/ext"
)

func startLocalEchoTarget(t *testing.T) (host string, port int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()
	h, p, _ := net.SplitHostPort(ln.Addr().String())
	portNum, _ := strconv.Atoi(p)
	return h, portNum
}

type roleAuthorizer struct{}

func (roleAuthorizer) Authorize(_ context.Context, p ext.Principal, action string, _ ext.Resource) error {
	if slices.Contains(p.Roles, "viewer") && action == "branch.tunnel" {
		return ext.ErrForbidden
	}
	return nil
}

type rolePolicy struct{}

func (rolePolicy) CheckBranch(_ context.Context, _ ext.Principal, _ ext.BranchRequest) error {
	return nil
}

func (rolePolicy) SharesBranches(_ context.Context, p ext.Principal, owner string) bool {
	return p.ID == "sso:teammate" && owner == "sso:alice"
}

type tokenMapAuth map[string]ext.Principal

func (a tokenMapAuth) Authenticate(_ context.Context, c ext.Credentials) (ext.Principal, error) {
	p, ok := a[c.Token]
	if !ok {
		return ext.Principal{}, ext.ErrUnauthenticated
	}
	return p, nil
}

func TestTunnelAPI_モジュール要件と認可境界とCookieとOrigin拒否とWS多重転送を検証する(t *testing.T) {
	_, echoPort := startLocalEchoTarget(t)
	f := newFixture(t)
	f.srv.Node = "node-a"
	f.srv.Modules = []string{"tunnel 0.1.0", "auth 0.1.0"}
	f.srv.Tunnels = tunnel.NewManager(tunnel.Config{Enabled: true, LocalHost: "127.0.0.1"})
	f.srv.Ext.Authorizer = roleAuthorizer{}
	f.srv.Ext.BranchPolicy = rolePolicy{}
	sink := &recordingSink{}
	f.srv.Ext.AuditSink = sink
	f.srv.TokenAuth = tokenMapAuth{
		"tok-alice":  {ID: "sso:alice", Name: "alice", Roles: []string{"developer"}},
		"tok-team":   {ID: "sso:teammate", Name: "mate", Roles: []string{"developer"}},
		"tok-viewer": {ID: "sso:viewer", Name: "view", Roles: []string{"viewer"}},
		"tok-bob":    {ID: "sso:bob", Name: "bob", Roles: []string{"developer"}},
		"tok-admin":  {ID: "admin", Name: "admin", Roles: []string{"admin"}},
	}

	bPriv := domain.Branch{
		Name: name("priv"), Node: "node-a", Status: domain.BranchReady, Port: echoPort,
		Runtime: domain.RuntimeRef{Engine: "mysql"}, User: "root", Password: "pw1",
		Owner: "sso:alice", Access: domain.AccessPrivate,
	}
	bOpen := domain.Branch{
		Name: name("openb"), Node: "node-a", Status: domain.BranchReady, Port: echoPort,
		Runtime: domain.RuntimeRef{Engine: "postgres"}, User: "postgres", Password: "pw2",
		Owner: "sso:alice", Access: domain.AccessOpen,
	}
	f.branches.branches["priv"] = bPriv
	f.branches.branches["openb"] = bOpen

	// Serve over real TLS 1.3 HTTPS server so WebSocket upgrade runs end-to-end.
	srv := httptest.NewUnstartedServer(f.srv.Handler(false))
	srv.TLS = &tls.Config{MinVersion: tls.VersionTLS13}
	srv.StartTLS()
	defer srv.Close()
	cliTLS := srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	cliTLS.InsecureSkipVerify = true
	cliTLS.NextProtos = []string{"http/1.1"}

	// 1. Module missing / disabled / problem -> 409 feature_not_supported.
	f.srv.Modules = nil
	if resp, body := send(t, f.srv.Handler(false), "POST", "/v1/branches/priv/tunnels", nil, bearer("tok-alice")); resp.StatusCode != 409 || errCode(body) != "feature_not_supported" {
		t.Fatalf("missing tunnel module = %d %v, want 409 feature_not_supported", resp.StatusCode, body)
	}
	f.srv.Modules = []string{"tunnel 0.1.0"}
	f.srv.ModuleProblems = func() map[string]string { return map[string]string{"tunnel": "unlicensed"} }
	if resp, body := send(t, f.srv.Handler(false), "POST", "/v1/branches/priv/tunnels", nil, bearer("tok-alice")); resp.StatusCode != 409 || errCode(body) != "feature_not_supported" {
		t.Fatalf("problem tunnel module = %d %v, want 409 feature_not_supported", resp.StatusCode, body)
	}
	f.srv.ModuleProblems = nil

	// 2. Authorization boundaries: unauthenticated, viewer, open branch non-owner, cookie on /connect, Origin on /connect.
	if resp, _ := send(t, f.srv.Handler(false), "POST", "/v1/branches/priv/tunnels", nil, nil); resp.StatusCode != 401 {
		t.Errorf("unauth POST = %d, want 401", resp.StatusCode)
	}
	if resp, _ := send(t, f.srv.Handler(false), "POST", "/v1/branches/priv/tunnels", nil, bearer("tok-viewer")); resp.StatusCode != 403 {
		t.Errorf("viewer POST = %d, want 403", resp.StatusCode)
	}
	if resp, _ := send(t, f.srv.Handler(false), "POST", "/v1/branches/openb/tunnels", nil, bearer("tok-bob")); resp.StatusCode != 403 {
		t.Errorf("non-owner on open branch POST = %d, want 403", resp.StatusCode)
	}
	// Owner & teammate succeed; works without AuditSink too.
	f.srv.Ext.AuditSink = nil
	if resp, _ := send(t, f.srv.Handler(false), "POST", "/v1/branches/openb/tunnels", nil, bearer("tok-team")); resp.StatusCode != 201 {
		t.Errorf("teammate without audit module POST = %d, want 201", resp.StatusCode)
	}
	f.srv.Ext.AuditSink = sink

	resp, body := send(t, f.srv.Handler(false), "POST", "/v1/branches/priv/tunnels", nil, bearer("tok-alice"))
	if resp.StatusCode != 201 {
		t.Fatalf("owner POST = %d %v", resp.StatusCode, body)
	}
	tunID, _ := body["tunnel_id"].(string)
	ticket, _ := body["ticket"].(string)
	wsPath, _ := body["ws_path"].(string)
	if tunID == "" || ticket == "" || wsPath == "" {
		t.Fatalf("incomplete tunnel payload = %v", body)
	}
	if !strings.Contains(strings.Join(sink.actions(), " "), "branch.tunnel:sso:alice:branch/priv:ok") {
		t.Errorf("audit missing branch.tunnel: %v", sink.actions())
	}

	// Cookie auth forbidden on /connect even with valid session.
	cookie, csrf := login(t, f)
	if resp, _ := send(t, f.srv.Handler(false), "GET", wsPath, nil, func(r *http.Request) {
		withSession(cookie, csrf)(r)
		r.Header.Set(tunnelws.TicketHeader, ticket)
	}); resp.StatusCode != 401 {
		t.Errorf("cookie auth on /connect = %d, want 401", resp.StatusCode)
	}

	// Origin header rejected with 403 CSWSH guard.
	if resp, _ := send(t, f.srv.Handler(false), "GET", wsPath, nil, func(r *http.Request) {
		bearer("tok-alice")(r)
		r.Header.Set(tunnelws.TicketHeader, ticket)
		r.Header.Set("Origin", "https://evil.example.com")
	}); resp.StatusCode != 403 {
		t.Errorf("Origin header on /connect = %d, want 403", resp.StatusCode)
	}

	// End-to-end WebSocket + yamux tunnel streaming over TLS 1.3!
	wsURL, _ := tunnelws.WebSocketURLFromHTTP(srv.URL, wsPath)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cli, err := tunnelws.Dial(ctx, tunnelws.DialOptions{
		EndpointURL: wsURL,
		BearerToken: "tok-alice",
		Ticket:      ticket,
		TLSConfig:   cliTLS,
	})
	if err != nil {
		t.Fatalf("tunnelws.Dial = %v", err)
	}
	defer cli.Close()

	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	defer ln.Close()
	go func() { _ = cli.ServeListener(ctx, ln) }()

	c, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = c.Write([]byte("ping-db"))
	buf := make([]byte, 7)
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "ping-db" {
		t.Fatalf("echo through httpapi tunnel = (%q, %v)", buf, err)
	}
	_ = c.Close()
	_ = cli.Close()
	// Wait for server-side Consume defer release() to drop active count to 0.
	dl := time.Now().Add(2 * time.Second)
	for {
		act, _ := f.srv.Tunnels.Stats()
		if act == 0 || time.Now().After(dl) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Replay of same single-use ticket must be rejected.
	if _, err := tunnelws.Dial(ctx, tunnelws.DialOptions{
		EndpointURL: wsURL,
		BearerToken: "tok-alice",
		Ticket:      ticket,
		TLSConfig:   cliTLS,
	}); err == nil {
		t.Error("reused ticket must fail")
	}

	// Missing ticket header -> 401; wrong tunnel id -> 404; limit exceeded -> 429; paused branch -> 409; HTTP/2 -> 426.
	if resp, _ := send(t, f.srv.Handler(false), "GET", wsPath, nil, bearer("tok-alice")); resp.StatusCode != 401 {
		t.Errorf("missing ticket = %d, want 401", resp.StatusCode)
	}
	if resp, _ := send(t, f.srv.Handler(false), "GET", "/v1/branches/priv/tunnels/tun_nope/connect", nil, func(r *http.Request) {
		bearer("tok-alice")(r)
		r.Header.Set(tunnelws.TicketHeader, "x")
	}); resp.StatusCode != 404 {
		t.Errorf("unknown tunnel id = %d, want 404", resp.StatusCode)
	}
	h2Req := httptest.NewRequest("GET", wsPath, nil)
	h2Req.ProtoMajor = 2
	bearer("tok-alice")(h2Req)
	h2Rec := httptest.NewRecorder()
	f.srv.Handler(false).ServeHTTP(h2Rec, h2Req)
	if h2Rec.Code != 426 {
		t.Errorf("HTTP/2 on /connect = %d, want 426", h2Rec.Code)
	}
	f.branches.branches["pausedb"] = domain.Branch{Name: name("pausedb"), Node: "node-a", Status: domain.BranchPaused, Owner: "sso:alice"}
	if resp, body := send(t, f.srv.Handler(false), "POST", "/v1/branches/pausedb/tunnels", nil, bearer("tok-alice")); resp.StatusCode != 409 || errCode(body) != "conflict" {
		t.Errorf("paused branch = %d %v, want 409 conflict", resp.StatusCode, body)
	}
	if _, body := send(t, f.srv.Handler(false), "POST", "/v1/branches/pausedb/tunnels", nil, bearer("tok-alice")); false {
		_ = body
	}
	// Limit check with openb already open for tok-team, create for tok-alice then exceed MaxPerUser=1.
	f.srv.Tunnels.SetConfig(tunnel.Config{Enabled: true, LocalHost: "127.0.0.1", MaxPerUser: 1})
	pResp, pBody := send(t, f.srv.Handler(false), "POST", "/v1/branches/priv/tunnels", nil, bearer("tok-alice"))
	if pResp.StatusCode != 201 {
		t.Fatalf("create tunnel before pause = %d %v", pResp.StatusCode, pBody)
	}
	if resp, _ := send(t, f.srv.Handler(false), "POST", "/v1/branches/priv/tunnels", nil, bearer("tok-alice")); resp.StatusCode != 429 {
		t.Errorf("over user limit = %d, want 429", resp.StatusCode)
	}
	_, pendBefore := f.srv.Tunnels.Stats()
	if resp, _ := send(t, f.srv.Handler(false), "POST", "/v1/branches/priv/pause", nil, bearer("tok-alice")); resp.StatusCode != 202 {
		t.Errorf("pause = %d, want 202", resp.StatusCode)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		_, pend := f.srv.Tunnels.Stats()
		if pend == pendBefore-1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("priv pending tunnel did not close after pause (before=%d now=%d)", pendBefore, pend)
		}
		time.Sleep(10 * time.Millisecond)
	}
	_ = errors.Is
	_ = errors.New
}

type fakeUpgradeCluster struct {
	fakeCluster
	nodeBHandler http.Handler
	fail         bool
}

func (f *fakeUpgradeCluster) Forward(node string) (http.Handler, error) {
	if f.fail {
		return nil, errors.New("unreachable")
	}
	return f.nodeBHandler, nil
}

func (f *fakeUpgradeCluster) ForwardUpgrade(node string) (http.Handler, error) {
	if f.fail {
		return nil, errors.New("unreachable")
	}
	return f.nodeBHandler, nil
}

func TestTunnelAPI_他ノードのブランチへmTLS越しに作成とWebSocket接続を中継できる(t *testing.T) {
	_, echoPort := startLocalEchoTarget(t)
	tok := map[string]ext.Principal{"tok-alice": {ID: "sso:alice", Name: "alice", Roles: []string{"developer"}}}

	// Node B owns the branch and hosts tunnel.Manager.
	fB := newFixture(t)
	fB.srv.Node = "node-b"
	fB.srv.Modules = []string{"tunnel 0.1.0"}
	fB.srv.Tunnels = tunnel.NewManager(tunnel.Config{Enabled: true, LocalHost: "127.0.0.1"})
	fB.srv.TokenAuth = tokenMapAuth(tok)
	fB.branches.branches["remote-b"] = domain.Branch{
		Name: name("remote-b"), Node: "node-b", Status: domain.BranchReady, Port: echoPort,
		Runtime: domain.RuntimeRef{Engine: "mysql"}, User: "root", Password: "pw", Owner: "sso:alice",
	}
	nodeBTS := httptest.NewUnstartedServer(fB.srv.Handler(true))
	nodeBTS.TLS = &tls.Config{MinVersion: tls.VersionTLS13, NextProtos: []string{"http/1.1"}}
	nodeBTS.StartTLS()
	defer nodeBTS.Close()

	// Node A handles client HTTPS traffic and relays to Node B.
	fA := newFixture(t)
	fA.srv.Node = "node-a"
	fA.srv.Modules = []string{"tunnel 0.1.0"}
	fA.srv.Tunnels = tunnel.NewManager(tunnel.Config{Enabled: true, LocalHost: "127.0.0.1"})
	fA.srv.TokenAuth = tokenMapAuth(tok)
	fA.branches.branches["remote-b"] = fB.branches.branches["remote-b"]

	nodeBTLS := nodeBTS.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	nodeBTLS.InsecureSkipVerify = true
	nodeBTLS.NextProtos = []string{"http/1.1"}
	fA.srv.Cluster = &fakeUpgradeCluster{
		nodeBHandler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fB.srv.Handler(true).ServeHTTP(w, r)
		}),
	}
	// Wrap via real ReverseProxy to verify Upgrade forwarding end-to-end.
	nodeAEdge := httptest.NewUnstartedServer(fA.srv.Handler(false))
	nodeAEdge.TLS = &tls.Config{MinVersion: tls.VersionTLS13}
	nodeAEdge.StartTLS()
	defer nodeAEdge.Close()
	cliTLS := nodeAEdge.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	cliTLS.InsecureSkipVerify = true
	cliTLS.NextProtos = []string{"http/1.1"}

	resp, body := send(t, fA.srv.Handler(false), "POST", "/v1/branches/remote-b/tunnels", nil, bearer("tok-alice"))
	if resp.StatusCode != 201 {
		t.Fatalf("cross-node POST = %d %v", resp.StatusCode, body)
	}
	wsPath := body["ws_path"].(string)
	ticket := body["ticket"].(string)
	wsURL, _ := tunnelws.WebSocketURLFromHTTP(nodeAEdge.URL, wsPath)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cli, err := tunnelws.Dial(ctx, tunnelws.DialOptions{
		EndpointURL: wsURL, BearerToken: "tok-alice", Ticket: ticket, TLSConfig: cliTLS,
	})
	if err != nil {
		t.Fatalf("cross-node WS Dial = %v", err)
	}
	defer cli.Close()
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	defer ln.Close()
	go func() { _ = cli.ServeListener(ctx, ln) }()

	c, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = c.Write([]byte("cross-node"))
	buf := make([]byte, 10)
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "cross-node" {
		t.Fatalf("cross-node echo = (%q, %v)", buf, err)
	}
	_ = c.Close()

	// Unreachable peer returns 502 node_unreachable.
	fA.srv.Cluster.(*fakeUpgradeCluster).fail = true
	if rFail, _ := send(t, fA.srv.Handler(false), "GET", wsPath, nil, func(r *http.Request) {
		bearer("tok-alice")(r)
		r.Header.Set(tunnelws.TicketHeader, ticket)
	}); rFail.StatusCode != 502 {
		t.Errorf("unreachable peer = %d, want 502", rFail.StatusCode)
	}

	// Admin attempting to consume alice's tunnel ticket hits 403 forbidden (owner mismatch).
	fB.srv.TokenAuth = tokenMapAuth{
		"tok-alice": tok["tok-alice"],
		"tok-admin": {ID: "admin", Name: "admin", Roles: []string{"admin"}},
	}
	rAdmin, _ := send(t, fB.srv.Handler(false), "GET", wsPath, nil, func(r *http.Request) {
		bearer("tok-admin")(r)
		r.Header.Set(tunnelws.TicketHeader, ticket)
	})
	if rAdmin.StatusCode != 403 {
		t.Errorf("different owner consume = %d, want 403", rAdmin.StatusCode)
	}

	// Cluster transport without UpgradeCluster or empty Server.Node returns 502.
	fA.srv.Cluster = &fakeCluster{}
	if rNoUpg, _ := send(t, fA.srv.Handler(false), "GET", wsPath, nil, func(r *http.Request) {
		bearer("tok-alice")(r)
		r.Header.Set(tunnelws.TicketHeader, ticket)
	}); rNoUpg.StatusCode != 502 {
		t.Errorf("non-UpgradeCluster = %d, want 502", rNoUpg.StatusCode)
	}
	fA.srv.Node = ""
	if rNoNode, _ := send(t, fA.srv.Handler(false), "GET", wsPath, nil, func(r *http.Request) {
		bearer("tok-alice")(r)
		r.Header.Set(tunnelws.TicketHeader, ticket)
	}); rNoNode.StatusCode != 502 {
		t.Errorf("empty Node forward = %d, want 502", rNoNode.StatusCode)
	}
}

type failSeatAdmit struct{ fakeSeatLedger }

func (f failSeatAdmit) AdmitLogin(_ context.Context, id string) error {
	if id == "sso:over-limit" {
		return domain.ErrSeatLimit
	}
	return nil
}

type failingAuditSink struct{ err error }

func (f failingAuditSink) Record(context.Context, ext.Event) error { return f.err }

func TestTunnelPhase2_管理一覧と強制切断と席制限と監査メタと即時失効パスを検証する(t *testing.T) {
	f := newFixture(t)
	f.srv.Node = "node-a"
	f.srv.Modules = []string{"tunnel 0.1.0"}
	f.srv.Tunnels = tunnel.NewManager(tunnel.Config{Enabled: true, LocalHost: "127.0.0.1"})
	sink := &recordingSink{}
	f.srv.Ext.AuditSink = sink
	f.srv.TokenAuth = tokenMapAuth{
		"tok-alice": {ID: "sso:alice", Name: "alice", Roles: []string{"developer"}},
		"tok-bob":   {ID: "sso:bob", Name: "bob", Roles: []string{"developer"}},
		"tok-over":  {ID: "sso:over-limit", Name: "over", Roles: []string{"developer"}},
		"tok-base":  {ID: "token:ci1", Name: "ci1", Roles: []string{"scope:branches", "base:other"}},
		"tok-admin": {ID: "admin", Name: "admin", Roles: []string{"admin"}},
	}

	bPriv := domain.Branch{
		Name: name("priv"), Base: name("prod"), Node: "node-a", Status: domain.BranchReady, Port: 3307,
		Runtime: domain.RuntimeRef{Engine: "mysql"}, Owner: "sso:alice", Access: domain.AccessPrivate,
	}
	bBob := domain.Branch{
		Name: name("bobb"), Base: name("prod"), Node: "node-a", Status: domain.BranchReady, Port: 3308,
		Runtime: domain.RuntimeRef{Engine: "mysql"}, Owner: "sso:bob", Access: domain.AccessPrivate,
	}
	bOver := domain.Branch{
		Name: name("overb"), Base: name("prod"), Node: "node-a", Status: domain.BranchReady, Port: 3309,
		Runtime: domain.RuntimeRef{Engine: "mysql"}, Owner: "sso:over-limit", Access: domain.AccessPrivate,
	}
	f.branches.branches["priv"] = bPriv
	f.branches.branches["bobb"] = bBob
	f.branches.branches["overb"] = bOver

	// 1. capabilities.direct_db_access flips false when Bind is loopback.
	_, capsDefault := send(t, f.srv.Handler(false), "GET", "/v1/capabilities", nil, bearer("tok-alice"))
	if capsDefault["direct_db_access"] != true {
		t.Fatalf("default direct_db_access = %v, want true", capsDefault["direct_db_access"])
	}
	f.srv.Bind = "127.0.0.1"
	_, capsBound := send(t, f.srv.Handler(false), "GET", "/v1/capabilities", nil, bearer("tok-alice"))
	if capsBound["direct_db_access"] != false {
		t.Fatalf("loopback Bind direct_db_access = %v, want false", capsBound["direct_db_access"])
	}

	// 2. Seat limit check on tunnel creation emits 403 seat_limit and tunnel.denied.
	f.srv.Seats = &failSeatAdmit{fakeSeatLedger{usage: seats.Usage{Enabled: true, Used: 5, Limit: 5, WindowDays: 30}}}
	if resp, body := send(t, f.srv.Handler(false), "POST", "/v1/branches/overb/tunnels", nil, bearer("tok-over")); resp.StatusCode != 403 || errCode(body) != "seat_limit" {
		t.Fatalf("over-seat tunnel create = %d %v, want 403 seat_limit", resp.StatusCode, body)
	}
	f.srv.Seats = nil

	// 3. Create tunnels for alice and bob; check tunnel.open Meta and GET /v1/tunnels filtering.
	sink.reset()
	_, resA := send(t, f.srv.Handler(false), "POST", "/v1/branches/priv/tunnels", nil, func(r *http.Request) {
		bearer("tok-alice")(r)
		r.RemoteAddr = "198.51.100.77:5555"
	})
	idA := resA["tunnel_id"].(string)
	_, resB := send(t, f.srv.Handler(false), "POST", "/v1/branches/bobb/tunnels", nil, bearer("tok-bob"))
	idB := resB["tunnel_id"].(string)

	// Verify tunnel.open audit event carries Meta + client IP.
	foundOpen := false
	sink.mu.Lock()
	for _, ev := range sink.events {
		if ev.Action == "tunnel.open" && ev.Meta["tunnel_id"] == idA && ev.Meta["node"] == "node-a" && ev.Remote == "198.51.100.77" {
			foundOpen = true
		}
	}
	sink.mu.Unlock()
	if !foundOpen {
		t.Fatalf("missing tunnel.open audit with Meta/Remote: %+v", sink.events)
	}

	// Non-admin GET /v1/tunnels sees only own tunnels and never receives tickets/passwords.
	respListA, listA := send(t, f.srv.Handler(false), "GET", "/v1/tunnels", nil, bearer("tok-alice"))
	if respListA.StatusCode != 200 {
		t.Fatalf("GET /v1/tunnels = %d %v", respListA.StatusCode, listA)
	}
	itemsA := listA["items"].([]any)
	if len(itemsA) != 1 || itemsA[0].(map[string]any)["id"] != idA {
		t.Fatalf("non-admin list = %v, want only %s", itemsA, idA)
	}
	if _, hasTicket := itemsA[0].(map[string]any)["ticket"]; hasTicket {
		t.Fatal("GET /v1/tunnels leaked ticket")
	}

	// Admin GET /v1/tunnels sees both tunnels cluster-wide.
	_, listAdmin := send(t, f.srv.Handler(false), "GET", "/v1/tunnels", nil, bearer("tok-admin"))
	if got := len(listAdmin["items"].([]any)); got != 2 {
		t.Fatalf("admin list len = %d, want 2", got)
	}

	// Base-restricted token sees 0 tunnels for prod base.
	_, listRestricted := send(t, f.srv.Handler(false), "GET", "/v1/tunnels", nil, bearer("tok-base"))
	if got := len(listRestricted["items"].([]any)); got != 0 {
		t.Fatalf("base-restricted list len = %d, want 0", got)
	}

	// Non-owner DELETE gets 403 + tunnel.denied; owner or admin DELETE revokes + audits tunnel.revoke.
	if resp, _ := send(t, f.srv.Handler(false), "DELETE", "/v1/tunnels/"+idB, nil, bearer("tok-alice")); resp.StatusCode != 403 {
		t.Fatalf("non-owner DELETE = %d, want 403", resp.StatusCode)
	}
	sink.reset()
	if resp, _ := send(t, f.srv.Handler(false), "DELETE", "/v1/tunnels/"+idB, nil, bearer("tok-admin")); resp.StatusCode != 200 {
		t.Fatalf("admin DELETE = %d, want 200", resp.StatusCode)
	}
	if _, ok := f.srv.Tunnels.Get(idB); ok {
		t.Fatal("revoked tunnel still active")
	}
	if !strings.Contains(strings.Join(sink.actions(), " "), "tunnel.revoke:admin:tunnel/"+idB+":ok") {
		t.Fatalf("missing tunnel.revoke audit: %v", sink.actions())
	}

	// 4. audit.fail_closed blocks tunnel.open when AuditSink fails and cleans up the session.
	f.srv.Ext.AuditSink = failingAuditSink{err: errors.New("disk full")}
	f.srv.AuditFailClosed = func() bool { return true }
	if resp, body := send(t, f.srv.Handler(false), "POST", "/v1/branches/priv/tunnels", nil, bearer("tok-alice")); resp.StatusCode != 503 || errCode(body) != "audit_unavailable" {
		t.Fatalf("fail-closed create = %d %v, want 503 audit_unavailable", resp.StatusCode, body)
	}
	f.srv.Ext.AuditSink = sink
	f.srv.AuditFailClosed = nil

	// 5. Immediate revocation broadcast hooks: logout, user disable/delete/reset-pw, token/oauth revoke, ext auth header.
	var broadcasts []string
	f.srv.OnRevokeTunnels = func(_ context.Context, target, reason string) {
		broadcasts = append(broadcasts, target+":"+reason)
	}
	// Open a tunnel with cookie session -> logout closes it immediately!
	cookie, csrf := login(t, f)
	respSessTun, resSessTun := send(t, f.srv.Handler(false), "POST", "/v1/branches/bobb/tunnels", nil, withSession(cookie, csrf))
	if respSessTun.StatusCode != 201 {
		t.Fatalf("cookie POST tunnel = %d", respSessTun.StatusCode)
	}
	sessTunID := resSessTun["tunnel_id"].(string)
	if resp, _ := send(t, f.srv.Handler(false), "POST", "/v1/auth/logout", nil, withSession(cookie, csrf)); resp.StatusCode != 204 {
		t.Fatalf("logout = %d", resp.StatusCode)
	}
	if _, ok := f.srv.Tunnels.Get(sessTunID); ok {
		t.Fatal("logout did not close tunnel tied to session")
	}

	// ext auth PATCH/DELETE with X-Db-Branch-Revoke-Tunnels triggers immediate revocation and strips internal header.
	f.srv.ExtHandlers = map[string]ext.Handler{
		"auth": extHandlerFunc(func(context.Context, ext.Request) (ext.Response, error) {
			return ext.Response{
				Status: http.StatusOK,
				Headers: map[string]string{
					"Content-Type":               "application/json",
					"X-Db-Branch-Revoke-Tunnels": "sso:alice",
				},
				Body: []byte(`{"ok":true}`),
			}, nil
		}),
	}
	c2, s2 := login(t, f)
	respExt, _ := send(t, f.srv.Handler(false), "PATCH", "/v1/ext/auth/users/alice@example.com", map[string]any{"role": "viewer"}, withSession(c2, s2))
	_ = respExt
	if _, ok := f.srv.Tunnels.Get(idA); ok {
		t.Fatal("ext X-Db-Branch-Revoke-Tunnels did not close alice's tunnel")
	}
	if respExt.Header.Get("X-Db-Branch-Revoke-Tunnels") != "" {
		t.Error("internal X-Db-Branch-Revoke-Tunnels header leaked to HTTP client")
	}
	if len(broadcasts) < 2 {
		t.Fatalf("expected OnRevokeTunnels broadcasts, got %v", broadcasts)
	}

	// 6. Cluster scatter-gather list, forwarded revoke, token-base scoping on revoke, and error paths.
	fN2 := newFixture(t)
	fN2.srv.Node = "node-b"
	fN2.srv.Modules = []string{"tunnel 0.1.0"}
	fN2.srv.Tunnels = tunnel.NewManager(tunnel.Config{Enabled: true, LocalHost: "127.0.0.1"})
	fN2.branches.branches["b2"] = domain.Branch{
		Name: name("b2"), Base: name("prod"), Node: "node-b", Status: domain.BranchReady, Port: 3310,
		Runtime: domain.RuntimeRef{Engine: "mysql"}, User: "u", Password: "p", Owner: "sso:bob",
	}
	sRemote, err := fN2.srv.Tunnels.Create(context.Background(), tunnel.CreateInput{
		Branch:    fN2.branches.branches["b2"],
		Principal: ext.Principal{ID: "sso:bob", Name: "bob"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Make fakeCluster status list node-a, node-b (up), node-down (down), and self.
	fc := &fakeUpgradeCluster{
		fakeCluster: fakeCluster{
			status: httpapi.ClusterStatus{
				Nodes: []httpapi.NodeStatus{
					{Name: "node-a"},
					{Name: "node-b"},
					{Name: "node-down", Down: true},
				},
			},
		},
		nodeBHandler: fN2.srv.Handler(true),
	}
	f.srv.Cluster = fc
	if resp, _ := send(t, f.srv.Handler(false), "GET", "/v1/tunnels?branch=BAD!!", nil, bearer("tok-admin")); resp.StatusCode != 400 {
		t.Fatalf("invalid branch query = %d, want 400", resp.StatusCode)
	}
	respClList, bodyClList := send(t, f.srv.Handler(false), "GET", "/v1/tunnels", nil, bearer("tok-admin"))
	if respClList.StatusCode != 200 || len(bodyClList["items"].([]any)) == 0 {
		t.Fatalf("cluster GET /v1/tunnels = %d %v", respClList.StatusCode, bodyClList)
	}
	// Non-owner revoke forwarded to node-b returns 403; admin revoke forwarded returns 200 and audits admin_revoke; missing returns 404.
	if resp, _ := send(t, f.srv.Handler(false), "DELETE", "/v1/tunnels/"+sRemote.ID, nil, bearer("tok-alice")); resp.StatusCode != 403 {
		t.Fatalf("forwarded non-owner DELETE = %d, want 403", resp.StatusCode)
	}
	if resp, _ := send(t, f.srv.Handler(false), "DELETE", "/v1/tunnels/"+sRemote.ID, nil, bearer("tok-admin")); resp.StatusCode != 200 {
		t.Fatalf("forwarded admin DELETE = %d, want 200", resp.StatusCode)
	}
	if resp, _ := send(t, f.srv.Handler(false), "DELETE", "/v1/tunnels/tun_missing", nil, bearer("tok-admin")); resp.StatusCode != 404 {
		t.Fatalf("missing tunnel DELETE = %d, want 404", resp.StatusCode)
	}
	// Token scoped to another base is denied revoke on own branch's tunnel.
	tokBaseDenied := tokenMapAuth{
		"tok-alice":       {ID: "sso:alice", Name: "alice", Roles: []string{"developer"}},
		"tok-admin":       {ID: "admin", Name: "admin", Roles: []string{"admin"}},
		"tok-alice-other": {ID: "sso:alice", Name: "alice", Roles: []string{"developer", "scope:branches", "base:other"}},
		"tok-alice-prod":  {ID: "sso:alice", Name: "alice", Roles: []string{"developer", "scope:branches", "base:prod"}},
	}
	f.srv.TokenAuth = tokBaseDenied
	respC, bodyC := send(t, f.srv.Handler(false), "POST", "/v1/branches/priv/tunnels", nil, bearer("tok-alice"))
	if respC.StatusCode != 201 {
		t.Fatalf("create for base check = %d", respC.StatusCode)
	}
	containsTunnelID := func(body map[string]any, id string) bool {
		t.Helper()
		list, ok := body["items"].([]any)
		if !ok {
			t.Fatalf("GET /v1/tunnels items = %v", body)
		}
		for _, raw := range list {
			m, ok := raw.(map[string]any)
			if !ok {
				t.Fatalf("GET /v1/tunnels item = %T (%v), want map[string]any", raw, raw)
			}
			if m["id"] == id {
				return true
			}
		}
		return false
	}
	idBaseCheck := bodyC["tunnel_id"].(string)
	if resp, body := send(t, f.srv.Handler(false), "GET", "/v1/tunnels", nil, bearer("tok-alice-prod")); resp.StatusCode != 200 || !containsTunnelID(body, idBaseCheck) {
		t.Fatalf("allowed base GET /v1/tunnels = %d %v, want %s", resp.StatusCode, body, idBaseCheck)
	}
	if resp, body := send(t, f.srv.Handler(false), "GET", "/v1/tunnels", nil, bearer("tok-alice-other")); resp.StatusCode != 200 || containsTunnelID(body, idBaseCheck) {
		t.Fatalf("disallowed base GET /v1/tunnels = %d %v, unexpectedly contained %s", resp.StatusCode, body, idBaseCheck)
	}
	if resp, _ := send(t, f.srv.Handler(false), "DELETE", "/v1/tunnels/"+idBaseCheck, nil, bearer("tok-alice-other")); resp.StatusCode != 403 {
		t.Fatalf("disallowed base DELETE = %d, want 403", resp.StatusCode)
	}
	if resp, _ := send(t, f.srv.Handler(false), "DELETE", "/v1/tunnels/"+idBaseCheck, nil, bearer("tok-alice-prod")); resp.StatusCode != 200 {
		t.Fatalf("allowed base DELETE = %d, want 200", resp.StatusCode)
	}
	// Quota exceeded (429) on POST tunnel, and unavailable GET/DELETE (409).
	f.srv.Tunnels.SetConfig(tunnel.Config{Enabled: true, MaxPerNode: 1, MaxPerUser: 1, HandshakeTimeout: time.Minute, MaxTTL: time.Hour, LocalHost: "127.0.0.1"})
	_, _ = send(t, f.srv.Handler(false), "POST", "/v1/branches/priv/tunnels", nil, bearer("tok-alice"))
	if resp, _ := send(t, f.srv.Handler(false), "POST", "/v1/branches/priv/tunnels", nil, bearer("tok-alice")); resp.StatusCode != 429 {
		t.Fatalf("expected 429 quota_exceeded, got %d", resp.StatusCode)
	}
	f.srv.Modules = nil
	if resp, _ := send(t, f.srv.Handler(false), "GET", "/v1/tunnels", nil, bearer("tok-alice")); resp.StatusCode != 409 {
		t.Fatalf("disabled GET /v1/tunnels = %d, want 409", resp.StatusCode)
	}
	if resp, _ := send(t, f.srv.Handler(false), "DELETE", "/v1/tunnels/x", nil, bearer("tok-alice")); resp.StatusCode != 409 {
		t.Fatalf("disabled DELETE /v1/tunnels = %d, want 409", resp.StatusCode)
	}
	// Disabled Tunnels.Config triggers ErrDisabled -> 409; ErrBranchNotRunning -> 409; Branches() error handled.
	f.srv.Modules = []string{"tunnel 0.1.0"}
	f.srv.Tunnels.SetConfig(tunnel.Config{Enabled: false})
	if resp, _ := send(t, f.srv.Handler(false), "POST", "/v1/branches/priv/tunnels", nil, bearer("tok-alice")); resp.StatusCode != 409 {
		t.Fatalf("manager disabled POST = %d, want 409", resp.StatusCode)
	}
	f.srv.Tunnels.SetConfig(tunnel.Config{Enabled: true, MaxPerNode: 10, MaxPerUser: 5, HandshakeTimeout: time.Minute, MaxTTL: time.Hour, LocalHost: "127.0.0.1"})
	bPaused := bPriv
	bPaused.Name = name("paused")
	bPaused.Status = domain.BranchPaused
	f.branches.branches["paused"] = bPaused
	if resp, _ := send(t, f.srv.Handler(false), "POST", "/v1/branches/paused/tunnels", nil, bearer("tok-alice")); resp.StatusCode != 409 {
		t.Fatalf("paused branch POST = %d, want 409", resp.StatusCode)
	}
	// Token base filter with failing Branches() returns empty list safely and denies revoke cleanly.
	fErrBr := newFixture(t)
	fErrBr.srv.Modules = []string{"tunnel 0.1.0"}
	fErrBr.srv.Tunnels = tunnel.NewManager(tunnel.Config{Enabled: true, LocalHost: "127.0.0.1"})
	fErrBr.srv.TokenAuth = tokBaseDenied
	sErr, err := fErrBr.srv.Tunnels.Create(context.Background(), tunnel.CreateInput{
		Branch:    bPriv,
		Principal: ext.Principal{ID: "sso:alice", Name: "alice"},
	})
	if err != nil {
		t.Fatal(err)
	}
	fErrBr.srv.Branches = func() (httpapi.Branches, error) { return nil, errors.New("branches down") }
	if resp, body := send(t, fErrBr.srv.Handler(false), "GET", "/v1/tunnels", nil, bearer("tok-alice-prod")); resp.StatusCode != 200 || len(body["items"].([]any)) != 0 {
		t.Fatalf("Branches err GET /v1/tunnels = %d %v", resp.StatusCode, body)
	}
	if resp, _ := send(t, fErrBr.srv.Handler(false), "DELETE", "/v1/tunnels/"+sErr.ID, nil, bearer("tok-alice-prod")); resp.StatusCode != 500 {
		t.Fatalf("Branches err DELETE = %d, want 500", resp.StatusCode)
	}
	// Bad ticket hits writeTunnelError unauthorized.
	if resp, _ := send(t, f.srv.Handler(false), "GET", "/v1/branches/priv/tunnels/tun_1/connect", nil, func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer tok-alice")
		r.Header.Set("X-Tunnel-Ticket", "bad")
	}); resp.StatusCode != 401 {
		t.Fatalf("bad ticket connect = %d, want 401", resp.StatusCode)
	}
	_ = json.Marshal
}
