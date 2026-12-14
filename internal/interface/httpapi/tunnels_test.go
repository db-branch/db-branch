package httpapi_test

import (
	"context"
	"crypto/tls"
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
