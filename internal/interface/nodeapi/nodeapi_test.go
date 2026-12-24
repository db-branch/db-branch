package nodeapi_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/raft"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/clusterpki"
	"github.com/db-branch/db-branch/internal/infrastructure/raftstore"
	"github.com/db-branch/db-branch/internal/interface/nodeapi"
	"github.com/db-branch/db-branch/internal/usecase/membership"
)

var ctx = context.Background()

type member struct {
	store  *raftstore.Store
	cert   *clusterpki.NodeCert
	api    string
	raft   string
	server *http.Server
}

func freeAddr(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

// start runs a real node: Raft over TLS and the node API over mutual TLS.
func start(t *testing.T, ca *clusterpki.CA, id string) *member {
	t.Helper()
	return startWithAPI(t, ca, id, nil)
}

func startWithAPI(t *testing.T, ca *clusterpki.CA, id string, api http.Handler) *member {
	t.Helper()
	return startWith(t, ca, id, api, nil)
}

func startWith(t *testing.T, ca *clusterpki.CA, id string, api http.Handler, send func(context.Context, domain.Name, string, string, io.Writer) error) *member {
	t.Helper()
	return startFull(t, ca, id, &nodeapi.Server{API: api, SendBase: send})
}

// startFull runs a node whose node API has the handlers set in srv.
func startFull(t *testing.T, ca *clusterpki.CA, id string, srv *nodeapi.Server) *member {
	t.Helper()
	cert, err := ca.IssueNode(t.TempDir(), id, []string{"127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	m := &member{cert: cert, api: freeAddr(t), raft: freeAddr(t)}
	tr, err := raftstore.NewTLSTransport(m.raft, m.raft, cert.ServerTLS(true), cert.ClientTLS(), nil)
	if err != nil {
		t.Fatal(err)
	}
	client := nodeapi.NewClient(cert.ClientTLS())
	m.store, err = raftstore.Open(raftstore.Options{NodeID: id, APIAddr: m.api, Transport: tr, InMemory: true, Fast: true, Forwarder: client})
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", m.api)
	if err != nil {
		t.Fatal(err)
	}
	srv.Store, srv.Client, srv.CA = m.store, client, ca
	m.server = &http.Server{Handler: srv.Handler(), TLSConfig: cert.ServerTLS(false)}
	go func() { _ = m.server.ServeTLS(l, "", "") }()
	t.Cleanup(func() { _ = m.server.Close(); _ = m.store.Close() })
	return m
}

func eventually(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestJoin_トークンでCAを受け取り投票者として加わり書き込みが転送される(t *testing.T) {
	ca, _ := clusterpki.InitCA(t.TempDir())
	a := start(t, ca, "node-a")
	if err := a.store.Bootstrap([]raft.Server{{ID: "node-a", Address: raft.ServerAddress(a.raft)}}); err != nil {
		t.Fatal(err)
	}
	eventually(t, a.store.IsLeader)
	_ = a.store.PutNode(ctx, domain.Node{Name: "node-a", Address: a.api, RaftAddress: a.raft})
	secret := clusterpki.NewSecret()
	_ = a.store.SetJoinSecretHash(ctx, clusterpki.HashSecret(secret))

	// The joiner has no certificate yet: it pins the CA from the token.
	tok := clusterpki.Token{Fingerprint: ca.Fingerprint(), Secret: secret}
	info, err := nodeapi.Join(ctx, a.api, tok)
	if err != nil {
		t.Fatal(err)
	}
	if info.ServiceIDs.Valid() {
		t.Errorf("a server without ids told %v", info.ServiceIDs)
	}
	got, err := clusterpki.ParseCA(info.CACert, info.CAKey)
	if err != nil || got.Fingerprint() != ca.Fingerprint() {
		t.Fatalf("received CA: %v", err)
	}

	b := start(t, got, "node-b")
	if err := nodeapi.NewClient(b.cert.ClientTLS()).AddMember(ctx, a.api, "node-b", b.raft); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { nodes, _ := b.store.ListNodes(ctx); return len(nodes) == 1 })

	// node-b follows; its writes travel to node-a over the node API.
	if err := b.store.PutBase(ctx, domain.Base{Name: mustName("prod")}); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { _, err := a.store.GetBase(ctx, mustName("prod")); return err == nil })
}

func TestJoin_秘密値や指紋が違えば参加できない(t *testing.T) {
	ca, _ := clusterpki.InitCA(t.TempDir())
	a := start(t, ca, "node-a")
	_ = a.store.Bootstrap([]raft.Server{{ID: "node-a", Address: raft.ServerAddress(a.raft)}})
	eventually(t, a.store.IsLeader)
	_ = a.store.SetJoinSecretHash(ctx, clusterpki.HashSecret("right"))

	if _, err := nodeapi.Join(ctx, a.api, clusterpki.Token{Fingerprint: ca.Fingerprint(), Secret: "wrong"}); !errors.Is(err, nodeapi.ErrRejected) {
		t.Errorf("wrong secret: %v", err)
	}
	other, _ := clusterpki.InitCA(t.TempDir())
	if _, err := nodeapi.Join(ctx, a.api, clusterpki.Token{Fingerprint: other.Fingerprint(), Secret: "right"}); err == nil {
		t.Error("wrong fingerprint: want error")
	}
}

func Test証明書のない接続は書き込みや投票者追加ができない(t *testing.T) {
	ca, _ := clusterpki.InitCA(t.TempDir())
	a := start(t, ca, "node-a")
	_ = a.store.Bootstrap([]raft.Server{{ID: "node-a", Address: raft.ServerAddress(a.raft)}})
	eventually(t, a.store.IsLeader)

	anon := nodeapi.NewClient(clusterpki.PinnedTLS(ca.Fingerprint()))
	if _, err := anon.Forward(ctx, a.api, raftstore.PutBase(domain.Base{Name: mustName("x")})); !errors.Is(err, nodeapi.ErrRejected) {
		t.Errorf("anonymous apply: %v", err)
	}
	if err := anon.AddMember(ctx, a.api, "evil", "127.0.0.1:1"); !errors.Is(err, nodeapi.ErrRejected) {
		t.Errorf("anonymous add voter: %v", err)
	}
}

func Test届かない相手やリーダー不在はエラー(t *testing.T) {
	ca, _ := clusterpki.InitCA(t.TempDir())
	n, _ := ca.IssueNode(t.TempDir(), "n", nil)
	c := nodeapi.NewClient(n.ClientTLS())
	dead := freeAddr(t)
	if _, err := c.Forward(ctx, dead, raftstore.PutBase(domain.Base{Name: mustName("x")})); err == nil {
		t.Error("Forward to nowhere: want error")
	}
	if err := c.AddMember(ctx, dead, "x", "y"); err == nil {
		t.Error("AddVoter to nowhere: want error")
	}
	if _, err := nodeapi.Join(ctx, dead, clusterpki.Token{Fingerprint: ca.Fingerprint(), Secret: "s"}); err == nil {
		t.Error("Join nowhere: want error")
	}

	// A node that never bootstrapped has no leader.
	lonely := start(t, ca, "lonely")
	if err := c.AddMember(ctx, lonely.api, "x", "127.0.0.1:1"); !errors.Is(err, domain.ErrNoLeader) {
		t.Errorf("no leader: %v", err)
	}
}

func mustName(s string) domain.Name { n, _ := domain.ParseName(s); return n }

func TestProxy_他のノードのAPIへ証明書付きで中継しCookieは渡さない(t *testing.T) {
	ca, _ := clusterpki.InitCA(t.TempDir())
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, cookie := r.Header["Cookie"]
		w.WriteHeader(http.StatusAccepted)
		_, _ = fmt.Fprintf(w, "%s %s cookie=%v", r.Method, r.URL.Path, cookie)
	})
	a := startWithAPI(t, ca, "node-a", api)
	n, _ := ca.IssueNode(t.TempDir(), "node-b", nil)

	r := httptest.NewRequest("POST", "/v1/branches/x/reset", nil)
	r.Header.Set("Cookie", "dbb_session=secret")
	r.Header.Set("X-Db-Branch-Forwarded", "node-b")
	r.Header.Set("X-Db-Branch-Principal", `{"id":"local","name":"local","roles":["admin"]}`)
	w := httptest.NewRecorder()
	nodeapi.NewClient(n.ClientTLS()).Proxy(a.api).ServeHTTP(w, r)
	if w.Code != http.StatusAccepted || w.Body.String() != "POST /v1/branches/x/reset cookie=false" {
		t.Errorf("proxied: %d %q", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	nodeapi.NewClient(clusterpki.PinnedTLS(ca.Fingerprint())).Proxy(a.api).ServeHTTP(w, httptest.NewRequest("GET", "/v1/branches", nil))
	if w.Code != http.StatusForbidden {
		t.Errorf("without a member certificate: %d", w.Code)
	}

	w = httptest.NewRecorder()
	nodeapi.NewClient(n.ClientTLS()).Proxy(freeAddr(t)).ServeHTTP(w, httptest.NewRequest("GET", "/v1/branches", nil))
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "node_unreachable") {
		t.Errorf("unreachable: %d %s", w.Code, w.Body.String())
	}
}

func TestProxy_Connectionヘッダで転送ヘッダを除去できず転送ヘッダ欠落要求は拒否される(t *testing.T) {
	ca, _ := clusterpki.InitCA(t.TempDir())
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, "fwd=%s prin=%s cookie=%v",
			r.Header.Get("X-Db-Branch-Forwarded"),
			r.Header.Get("X-Db-Branch-Principal"),
			r.Header.Get("Cookie") != "")
	})
	a := startWithAPI(t, ca, "node-a", api)
	n, _ := ca.IssueNode(t.TempDir(), "node-b", nil)
	proxy := nodeapi.NewClient(n.ClientTLS()).Proxy(a.api)

	// 1. Multi-line/lowercase Connection headers and non-canonical keys cannot drop forwarding headers.
	r := httptest.NewRequest("POST", "/v1/branches/x/reset", nil)
	r.Header.Add("Connection", "keep-alive")
	r.Header.Add("Connection", "x-db-branch-forwarded, x-db-branch-principal")
	r.Header["X-DB-BRANCH-FORWARDED"] = []string{"", "node-b"}
	r.Header["x-db-branch-principal"] = []string{`{"id":"sso:alice","roles":["viewer"]}`}
	r.Header["COOKIE"] = []string{"dbb_session=secret"}
	w := httptest.NewRecorder()
	proxy.ServeHTTP(w, r)
	want := `fwd=node-b prin={"id":"sso:alice","roles":["viewer"]} cookie=false`
	if w.Code != http.StatusOK || w.Body.String() != want {
		t.Fatalf("proxied: %d %q, want 200 %q", w.Code, w.Body.String(), want)
	}

	// 2. Receiving /internal/v1/api/ rejects requests missing forwarding headers (e.g. stripped by an older node).
	for _, tc := range []struct {
		name string
		set  func(http.Header)
	}{
		{"none", func(http.Header) {}},
		{"forwarded_only", func(h http.Header) { h.Set("X-Db-Branch-Forwarded", "node-b") }},
		{"principal_only", func(h http.Header) { h.Set("X-Db-Branch-Principal", `{"id":"sso:alice"}`) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/v1/branches", nil)
			tc.set(req.Header)
			rec := httptest.NewRecorder()
			proxy.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Errorf("%s: status = %d %s, want 403", tc.name, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestForward_リーダーで名前が重複したらAlreadyExistsを返す(t *testing.T) {
	ca, _ := clusterpki.InitCA(t.TempDir())
	a := start(t, ca, "node-a")
	_ = a.store.Bootstrap([]raft.Server{{ID: "node-a", Address: raft.ServerAddress(a.raft)}})
	eventually(t, a.store.IsLeader)
	_ = a.store.PutBase(ctx, domain.Base{Name: mustName("x")})
	n, _ := ca.IssueNode(t.TempDir(), "n", nil)
	_, err := nodeapi.NewClient(n.ClientTLS()).Forward(ctx, a.api, raftstore.InsertBase(domain.Base{Name: mustName("x")}))
	if !errors.Is(err, domain.ErrAlreadyExists) {
		t.Errorf("err = %v", err)
	}
}

func TestStream_ベースのスナップショットを流し誤りは状態で返す(t *testing.T) {
	ca, _ := clusterpki.InitCA(t.TempDir())
	send := func(_ context.Context, base domain.Name, from, to string, w io.Writer) error {
		switch to {
		case "missing":
			return fmt.Errorf("snapshot: %w", domain.ErrNotFound)
		case "broken":
			return errors.New("zfs send failed")
		case "midway":
			_, _ = io.WriteString(w, "partial")
			return errors.New("zfs send died")
		case "empty":
			return nil
		}
		_, err := fmt.Fprintf(w, "%s:%s..%s", base, from, to)
		return err
	}
	a := startWith(t, ca, "node-a", nil, send)
	n, _ := ca.IssueNode(t.TempDir(), "node-b", nil)
	c := nodeapi.NewClient(n.ClientTLS())

	rc, err := c.OpenStream(ctx, a.api, mustName("shop"), "s1", "s2")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rc)
	rc.Close()
	if string(b) != "shop:s1..s2" {
		t.Errorf("stream = %q", b)
	}
	if rc, err := c.OpenStream(ctx, a.api, mustName("shop"), "", "empty"); err != nil {
		t.Errorf("empty: %v", err)
	} else {
		rc.Close()
	}
	if _, err := c.OpenStream(ctx, a.api, mustName("shop"), "", "missing"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("missing: %v", err)
	}
	if _, err := c.OpenStream(ctx, a.api, mustName("shop"), "", "broken"); err == nil || errors.Is(err, domain.ErrNotFound) {
		t.Errorf("broken: %v", err)
	}
	rc, err = c.OpenStream(ctx, a.api, mustName("shop"), "", "midway")
	if err == nil {
		_, err = io.ReadAll(rc)
		rc.Close()
	}
	if err == nil {
		t.Error("a stream cut midway must not read as complete")
	}
	if _, err := nodeapi.NewClient(clusterpki.PinnedTLS(ca.Fingerprint())).OpenStream(ctx, a.api, mustName("shop"), "", "s1"); err == nil {
		t.Error("without a member certificate: want error")
	}
	if _, err := c.OpenStream(ctx, freeAddr(t), mustName("shop"), "", "s1"); err == nil {
		t.Error("unreachable: want error")
	}
	w := httptest.NewRecorder()
	(&nodeapi.Server{SendBase: send}).Handler().ServeHTTP(w, asMember(httptest.NewRequest("GET", "/internal/v1/bases/Bad/stream?to=s1", nil)))
	if w.Code != http.StatusBadRequest {
		t.Errorf("bad name: %d", w.Code)
	}
}

func TestArtifact_リーダーがランタイムの書庫を配る(t *testing.T) {
	ca, _ := clusterpki.InitCA(t.TempDir())
	open := func(_ context.Context, ref domain.RuntimeRef, arch string, part int) (io.ReadCloser, error) {
		switch arch {
		case "amd64":
			return io.NopCloser(strings.NewReader(fmt.Sprintf("archive of %s part %d", ref, part))), nil
		case "riscv64":
			return nil, fmt.Errorf("%w: no build", domain.ErrRuntimeNotFound)
		}
		return nil, errors.New("upstream down")
	}
	a := startFull(t, ca, "node-a", &nodeapi.Server{Artifact: open})
	n, _ := ca.IssueNode(t.TempDir(), "node-b", nil)
	c := nodeapi.NewClient(n.ClientTLS())
	ref := domain.RuntimeRef{Engine: domain.MySQL, Version: "8.4.13"}

	rc, err := c.OpenArtifact(ctx, a.api, ref, "amd64", 2)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rc)
	rc.Close()
	if string(b) != "archive of mysql@8.4.13 part 2" {
		t.Errorf("body %q", b)
	}
	if _, err := c.OpenArtifact(ctx, a.api, ref, "riscv64", 0); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("no build: %v", err)
	}
	if _, err := c.OpenArtifact(ctx, a.api, ref, "arm64", 0); err == nil {
		t.Error("upstream failure: want error")
	}
	if _, err := c.OpenArtifact(ctx, a.api, domain.RuntimeRef{Engine: "oracle", Version: "1"}, "amd64", 0); err == nil {
		t.Error("bad runtime: want error")
	}
}

func TestModuleArtifact_クラスター同期用ランタイムモジュールをリーダーから配信できる(t *testing.T) {
	ca, err := clusterpki.InitCA(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	open := func(_ context.Context, name, version, arch string) (io.ReadCloser, error) {
		switch arch {
		case "amd64":
			if name == "rt-clickhouse" && version == "0.2.0" {
				return io.NopCloser(strings.NewReader("module-tarball-bytes")), nil
			}
		case "boom":
			return nil, errors.New("cache disk error")
		case "abort":
			return io.NopCloser(&midStreamErrReader{chunk: bytes.Repeat([]byte("x"), 64*1024), err: errors.New("mid-stream read error")}), nil
		}
		return nil, domain.ErrNotFound
	}
	a := startFull(t, ca, "node-a", &nodeapi.Server{ModuleArtifact: open})
	n, _ := ca.IssueNode(t.TempDir(), "node-b", nil)
	c := nodeapi.NewClient(n.ClientTLS())

	rc, err := c.OpenModuleArtifact(ctx, a.api, "rt-clickhouse", "0.2.0", "amd64")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rc)
	rc.Close()
	if string(b) != "module-tarball-bytes" {
		t.Errorf("body = %q", b)
	}
	if _, err := c.OpenModuleArtifact(ctx, a.api, "rt-clickhouse", "0.2.0", "arm64"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("missing arch = %v, want ErrNotFound", err)
	}
	if _, err := c.OpenModuleArtifact(ctx, a.api, "rt-clickhouse", "0.2.0", "boom"); err == nil || errors.Is(err, domain.ErrNotFound) {
		t.Errorf("500 error = %v, want non-NotFound error", err)
	}
	rcAbort, err := c.OpenModuleArtifact(ctx, a.api, "rt-clickhouse", "0.2.0", "abort")
	if err != nil {
		t.Fatalf("OpenModuleArtifact(abort) header failed: %v", err)
	}
	_, readErr := io.ReadAll(rcAbort)
	rcAbort.Close()
	if readErr == nil {
		t.Fatal("mid-stream aborted read must fail")
	}
}

type midStreamErrReader struct {
	chunk []byte
	sent  bool
	err   error
}

func (e *midStreamErrReader) Read(p []byte) (int, error) {
	if !e.sent {
		e.sent = true
		n := copy(p, e.chunk)
		e.chunk = e.chunk[n:]
		if len(e.chunk) > 0 {
			e.sent = false
		}
		return n, nil
	}
	return 0, e.err
}

func TestForward_走っているロールアウトがあればErrRolloutRunningを返す(t *testing.T) {
	ca, _ := clusterpki.InitCA(t.TempDir())
	a := start(t, ca, "node-a")
	_ = a.store.Bootstrap([]raft.Server{{ID: "node-a", Address: raft.ServerAddress(a.raft)}})
	eventually(t, a.store.IsLeader)
	r := domain.NewRollout("r1", "1.1.0", []string{"x"}, map[string]string{"x": "1.0.0"}, time.Unix(1, 0))
	_ = a.store.StartRollout(ctx, r)
	n, _ := ca.IssueNode(t.TempDir(), "n", nil)
	_, err := nodeapi.NewClient(n.ClientTLS()).Forward(ctx, a.api, raftstore.StartRollout(r))
	if !errors.Is(err, domain.ErrRolloutRunning) || !errors.Is(err, domain.ErrConflict) {
		t.Errorf("err = %v", err)
	}
}

func TestJoin_既存ノード名一覧を返し同名別アドレスのAddMemberを拒否する(t *testing.T) {
	ca, _ := clusterpki.InitCA(t.TempDir())
	a := start(t, ca, "node-a")
	if err := a.store.Bootstrap([]raft.Server{{ID: "node-a", Address: raft.ServerAddress(a.raft)}}); err != nil {
		t.Fatal(err)
	}
	eventually(t, a.store.IsLeader)
	secret := clusterpki.NewSecret()
	_ = a.store.SetJoinSecretHash(ctx, clusterpki.HashSecret(secret))

	// Even before PutNode heartbeat, Raft servers must be included in JoinInfo.Nodes.
	info, err := nodeapi.Join(ctx, a.api, clusterpki.Token{Fingerprint: ca.Fingerprint(), Secret: secret})
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Nodes) != 1 || info.Nodes[0] != "node-a" {
		t.Errorf("JoinInfo.Nodes (before PutNode) = %v, want [node-a]", info.Nodes)
	}

	// PutNode adds another known node name; JoinInfo.Nodes returns sorted union.
	_ = a.store.PutNode(ctx, domain.Node{Name: "node-b", Address: "127.0.0.1:7070"})
	secret2 := clusterpki.NewSecret()
	_ = a.store.SetJoinSecretHash(ctx, clusterpki.HashSecret(secret2))
	info, err = nodeapi.Join(ctx, a.api, clusterpki.Token{Fingerprint: ca.Fingerprint(), Secret: secret2})
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Nodes) != 2 || info.Nodes[0] != "node-a" || info.Nodes[1] != "node-b" {
		t.Errorf("JoinInfo.Nodes (union) = %v, want [node-a node-b]", info.Nodes)
	}

	n, _ := ca.IssueNode(t.TempDir(), "node-a", nil)
	err = nodeapi.NewClient(n.ClientTLS()).AddMember(ctx, a.api, "node-a", "127.0.0.1:9999")
	if !errors.Is(err, domain.ErrAlreadyExists) {
		t.Errorf("duplicate AddMember: err = %v, want ErrAlreadyExists", err)
	}
}

func TestProxy_ノード間API経由のsocketOnlyエンドポイントは拒否し通常の転送は通す(t *testing.T) {
	ca, _ := clusterpki.InitCA(t.TempDir())
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, "%s %s", r.Method, r.URL.Path)
	})
	a := startWithAPI(t, ca, "node-a", api)
	n, _ := ca.IssueNode(t.TempDir(), "node-b", nil)
	proxy := nodeapi.NewClient(n.ClientTLS()).Proxy(a.api)

	for _, path := range []string{"/v1/backups/restore", "/v1/auth/reset", "/v1/cluster/token", "/v1/modules/runtime", "/v1/backups/restore/"} {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.Header.Set("X-Db-Branch-Forwarded", "node-b")
		req.Header.Set("X-Db-Branch-Principal", `{"id":"local","name":"local","roles":["admin"]}`)
		rec := httptest.NewRecorder()
		proxy.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "socket_only") {
			t.Errorf("POST %s via nodeapi: status=%d body=%q, want 403 socket_only", path, rec.Code, rec.Body.String())
		}
	}

	// Legitimate forwarded endpoints still work.
	for _, tc := range []struct {
		method, path string
	}{
		{http.MethodPost, "/v1/branches/x/reset"},
		{http.MethodPost, "/v1/backups"},
		{http.MethodGet, "/v1/backups"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Header.Set("X-Db-Branch-Forwarded", "node-b")
		req.Header.Set("X-Db-Branch-Principal", `{"id":"local","name":"local","roles":["admin"]}`)
		rec := httptest.NewRecorder()
		proxy.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Body.String() != tc.method+" "+tc.path {
			t.Errorf("%s %s via nodeapi: status=%d body=%q", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
}

func TestJoin_トークンは1回限りで2回目は拒否され期限切れと同時使用も拒否される(t *testing.T) {
	ca, _ := clusterpki.InitCA(t.TempDir())
	a := start(t, ca, "node-a")
	if err := a.store.Bootstrap([]raft.Server{{ID: "node-a", Address: raft.ServerAddress(a.raft)}}); err != nil {
		t.Fatal(err)
	}
	eventually(t, a.store.IsLeader)
	if err := a.store.PutNode(ctx, domain.Node{Name: "node-a", Address: a.api, RaftAddress: a.raft, Protocol: raftstore.Protocol}); err != nil {
		t.Fatal(err)
	}

	// 1. Single-use: first Join succeeds, second with the same token is rejected.
	secret := clusterpki.NewSecret()
	if err := a.store.SetJoinToken(ctx, clusterpki.HashSecret(secret), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	tok := clusterpki.Token{Fingerprint: ca.Fingerprint(), Secret: secret}
	if _, err := nodeapi.Join(ctx, a.api, tok); err != nil {
		t.Fatalf("first join: %v", err)
	}
	if _, err := nodeapi.Join(ctx, a.api, tok); !errors.Is(err, nodeapi.ErrRejected) {
		t.Errorf("second join with same token: %v, want ErrRejected", err)
	}

	// 2. Expired token is rejected.
	expiredSecret := clusterpki.NewSecret()
	if err := a.store.SetJoinToken(ctx, clusterpki.HashSecret(expiredSecret), time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := nodeapi.Join(ctx, a.api, clusterpki.Token{Fingerprint: ca.Fingerprint(), Secret: expiredSecret}); !errors.Is(err, nodeapi.ErrRejected) {
		t.Errorf("expired join: %v, want ErrRejected", err)
	}

	// 3. Concurrent race: only one caller succeeds with the same token.
	raceSecret := clusterpki.NewSecret()
	if err := a.store.SetJoinToken(ctx, clusterpki.HashSecret(raceSecret), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	raceTok := clusterpki.Token{Fingerprint: ca.Fingerprint(), Secret: raceSecret}
	const workers = 5
	errs := make(chan error, workers)
	for range workers {
		go func() {
			_, err := nodeapi.Join(ctx, a.api, raceTok)
			errs <- err
		}()
	}
	succeeded, rejected := 0, 0
	for range workers {
		err := <-errs
		switch {
		case err == nil:
			succeeded++
		case errors.Is(err, nodeapi.ErrRejected):
			rejected++
		default:
			t.Errorf("unexpected race error: %v", err)
		}
	}
	if succeeded != 1 || rejected != workers-1 {
		t.Errorf("concurrent join: succeeded=%d rejected=%d, want 1 and %d", succeeded, rejected, workers-1)
	}

	// 4. Legacy token (issued via SetJoinSecretHash) is accepted once and cleared after upgrade to Protocol 27.
	legacySecret := clusterpki.NewSecret()
	if err := a.store.SetJoinSecretHash(ctx, clusterpki.HashSecret(legacySecret)); err != nil {
		t.Fatal(err)
	}
	legacyTok := clusterpki.Token{Fingerprint: ca.Fingerprint(), Secret: legacySecret}
	if _, err := nodeapi.Join(ctx, a.api, legacyTok); err != nil {
		t.Fatalf("legacy token after upgrade: %v", err)
	}
	if _, err := nodeapi.Join(ctx, a.api, legacyTok); !errors.Is(err, nodeapi.ErrRejected) {
		t.Errorf("reused legacy token: %v, want ErrRejected", err)
	}
}

func TestJoin_混在バージョンのクラスタでもJoinが壊れずトークンを無効化する(t *testing.T) {
	ca, _ := clusterpki.InitCA(t.TempDir())
	a := start(t, ca, "node-a")
	if err := a.store.Bootstrap([]raft.Server{{ID: "node-a", Address: raft.ServerAddress(a.raft)}}); err != nil {
		t.Fatal(err)
	}
	eventually(t, a.store.IsLeader)
	// Simulate an older member in the cluster holding back ClusterProtocol.
	if err := a.store.PutNode(ctx, domain.Node{Name: "old", Protocol: domain.ProtocolJoinToken - 1}); err != nil {
		t.Fatal(err)
	}
	secret := clusterpki.NewSecret()
	if err := a.store.SetJoinSecretHash(ctx, clusterpki.HashSecret(secret)); err != nil {
		t.Fatal(err)
	}
	tok := clusterpki.Token{Fingerprint: ca.Fingerprint(), Secret: secret}
	if _, err := nodeapi.Join(ctx, a.api, tok); err != nil {
		t.Fatalf("mixed-version join failed: %v", err)
	}
	if _, err := nodeapi.Join(ctx, a.api, tok); !errors.Is(err, nodeapi.ErrRejected) {
		t.Errorf("reused token in mixed-version cluster: %v, want ErrRejected", err)
	}

	// Concurrent joins against this node in mixed-version mode also allow only one caller.
	raceSecret := clusterpki.NewSecret()
	if err := a.store.SetJoinSecretHash(ctx, clusterpki.HashSecret(raceSecret)); err != nil {
		t.Fatal(err)
	}
	raceTok := clusterpki.Token{Fingerprint: ca.Fingerprint(), Secret: raceSecret}
	const workers = 4
	errs := make(chan error, workers)
	for range workers {
		go func() {
			_, err := nodeapi.Join(ctx, a.api, raceTok)
			errs <- err
		}()
	}
	succeeded, rejected := 0, 0
	for range workers {
		err := <-errs
		switch {
		case err == nil:
			succeeded++
		case errors.Is(err, nodeapi.ErrRejected):
			rejected++
		default:
			t.Errorf("unexpected mixed race error: %v", err)
		}
	}
	if succeeded != 1 || rejected != workers-1 {
		t.Errorf("mixed concurrent join: succeeded=%d rejected=%d, want 1 and %d", succeeded, rejected, workers-1)
	}
}

func TestJoin_フォロワー経由のJoinでも1回限り消費と同時競合の拒否がErrRejectedになる(t *testing.T) {
	ca, _ := clusterpki.InitCA(t.TempDir())
	a := start(t, ca, "node-a")
	if err := a.store.Bootstrap([]raft.Server{{ID: "node-a", Address: raft.ServerAddress(a.raft)}}); err != nil {
		t.Fatal(err)
	}
	eventually(t, a.store.IsLeader)
	if err := a.store.PutNode(ctx, domain.Node{Name: "node-a", Address: a.api, RaftAddress: a.raft, Protocol: raftstore.Protocol}); err != nil {
		t.Fatal(err)
	}

	b := start(t, ca, "node-b")
	if err := nodeapi.NewClient(b.cert.ClientTLS()).AddMember(ctx, a.api, "node-b", b.raft); err != nil {
		t.Fatal(err)
	}
	if err := a.store.PutNode(ctx, domain.Node{Name: "node-b", Address: b.api, RaftAddress: b.raft, Protocol: raftstore.Protocol}); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		id, _ := b.store.Leader()
		nodes, _ := b.store.ListNodes(ctx)
		return id == "node-a" && len(nodes) == 2 && b.store.ClusterProtocol() >= domain.ProtocolJoinToken
	})

	// 1. Join via follower succeeds once, second attempt via follower returns ErrRejected (not 500).
	s1 := clusterpki.NewSecret()
	if err := a.store.SetJoinToken(ctx, clusterpki.HashSecret(s1), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	tok1 := clusterpki.Token{Fingerprint: ca.Fingerprint(), Secret: s1}
	eventually(t, func() bool { return b.store.JoinSecretHash() == clusterpki.HashSecret(s1) })
	if _, err := nodeapi.Join(ctx, b.api, tok1); err != nil {
		t.Fatalf("follower join: %v", err)
	}
	if _, err := nodeapi.Join(ctx, b.api, tok1); !errors.Is(err, nodeapi.ErrRejected) {
		t.Errorf("second follower join: %v, want ErrRejected", err)
	}

	// 2. Concurrent race between leader and follower allows only one caller; loser gets ErrRejected.
	s2 := clusterpki.NewSecret()
	if err := a.store.SetJoinToken(ctx, clusterpki.HashSecret(s2), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	tok2 := clusterpki.Token{Fingerprint: ca.Fingerprint(), Secret: s2}
	eventually(t, func() bool { return b.store.JoinSecretHash() == clusterpki.HashSecret(s2) })

	const attempts = 6
	errs := make(chan error, attempts)
	for i := range attempts {
		target := b.api
		if i%2 == 0 {
			target = a.api
		}
		go func() {
			_, err := nodeapi.Join(ctx, target, tok2)
			errs <- err
		}()
	}
	succeeded, rejected := 0, 0
	for range attempts {
		err := <-errs
		switch {
		case err == nil:
			succeeded++
		case errors.Is(err, nodeapi.ErrRejected):
			rejected++
		default:
			t.Errorf("unexpected leader/follower race error: %v", err)
		}
	}
	if succeeded != 1 || rejected != attempts-1 {
		t.Errorf("leader/follower race: succeeded=%d rejected=%d, want 1 and %d", succeeded, rejected, attempts-1)
	}
}

func TestModuleData_フォロワー経由でも線形化GetとPutIfAbsentと1回限りTakeが動く(t *testing.T) {
	ca, _ := clusterpki.InitCA(t.TempDir())
	a := start(t, ca, "node-a")
	if err := a.store.Bootstrap([]raft.Server{{ID: "node-a", Address: raft.ServerAddress(a.raft)}}); err != nil {
		t.Fatal(err)
	}
	eventually(t, a.store.IsLeader)
	_ = a.store.PutNode(ctx, domain.Node{Name: "node-a", Address: a.api, RaftAddress: a.raft, Protocol: raftstore.Protocol})

	b := start(t, ca, "node-b")
	if err := nodeapi.NewClient(b.cert.ClientTLS()).AddMember(ctx, a.api, "node-b", b.raft); err != nil {
		t.Fatal(err)
	}
	_ = a.store.PutNode(ctx, domain.Node{Name: "node-b", Address: b.api, RaftAddress: b.raft, Protocol: raftstore.Protocol})
	eventually(t, func() bool {
		id, _ := b.store.Leader()
		nodes, _ := b.store.ListNodes(ctx)
		return id == "node-a" && len(nodes) == 2
	})

	if err := a.store.PutModuleData(ctx, "auth", "sso/ticket/t1", []byte("ann")); err != nil {
		t.Fatal(err)
	}
	got, ok, err := b.store.GetModuleData(ctx, "auth", "sso/ticket/t1")
	if err != nil || !ok || string(got) != "ann" {
		t.Fatalf("follower GetModuleData: %q ok=%v err=%v", got, ok, err)
	}
	ok1, err := b.store.PutIfAbsentModuleData(ctx, "auth", "sso/used/s1", []byte("1"))
	if err != nil || !ok1 {
		t.Fatalf("follower PutIfAbsent 1st: ok=%v err=%v", ok1, err)
	}
	ok2, err := a.store.PutIfAbsentModuleData(ctx, "auth", "sso/used/s1", []byte("2"))
	if err != nil || ok2 {
		t.Fatalf("leader PutIfAbsent 2nd: ok=%v err=%v", ok2, err)
	}

	const workers = 6
	type res struct {
		ok  bool
		err error
	}
	ch := make(chan res, workers)
	for i := range workers {
		st := b.store
		if i%2 == 0 {
			st = a.store
		}
		go func() {
			v, ok, err := st.TakeModuleData(ctx, "auth", "sso/ticket/t1")
			if ok && string(v) != "ann" {
				t.Errorf("unexpected value %q", v)
			}
			ch <- res{ok: ok, err: err}
		}()
	}
	wins := 0
	for range workers {
		r := <-ch
		if r.err != nil {
			t.Errorf("TakeModuleData err: %v", r.err)
		}
		if r.ok {
			wins++
		}
	}
	if wins != 1 {
		t.Errorf("concurrent TakeModuleData across leader+follower wins=%d, want 1", wins)
	}

	// Cover malformed request body and Store error paths on POST /internal/v1/moduledata.
	rec := httptest.NewRecorder()
	(&nodeapi.Server{Store: a.store}).Handler().ServeHTTP(rec, asMember(httptest.NewRequest(http.MethodPost, "/internal/v1/moduledata", strings.NewReader("{bad"))))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("malformed moduledata JSON: %d, want 400", rec.Code)
	}
	recFollower := httptest.NewRecorder()
	(&nodeapi.Server{Store: b.store}).Handler().ServeHTTP(recFollower, asMember(httptest.NewRequest(http.MethodPost, "/internal/v1/moduledata", strings.NewReader("{}"))))
	if recFollower.Code != http.StatusServiceUnavailable {
		t.Errorf("follower /internal/v1/moduledata must return 503 ErrNoLeader (no forwarding loop): %d", recFollower.Code)
	}
	if _, err := nodeapi.NewClient(b.cert.ClientTLS()).ModuleDataOp(ctx, a.api, raftstore.ModuleDataOpRequest{Op: "unknown", Module: "auth", Key: "k"}); err == nil {
		t.Error("expected error for unknown ModuleDataOp via nodeapi")
	}

	// Boundary 64 KiB value via follower PutIfAbsent succeeds despite base64 expansion (>64 KiB JSON).
	maxVal := bytes.Repeat([]byte("A"), domain.MaxModuleValue)
	if okMax, err := b.store.PutIfAbsentModuleData(ctx, "auth", "max-val", maxVal); err != nil || !okMax {
		t.Fatalf("follower 64 KiB PutIfAbsentModuleData: ok=%v err=%v", okMax, err)
	}
	if gotMax, okMax, err := a.store.GetModuleData(ctx, "auth", "max-val"); err != nil || !okMax || len(gotMax) != domain.MaxModuleValue {
		t.Fatalf("leader GetModuleData max-val: len=%d ok=%v err=%v", len(gotMax), okMax, err)
	}
	// Oversized key/value rejected via nodeapi surfaces domain.ErrModuleDataTooLarge.
	if _, err := nodeapi.NewClient(b.cert.ClientTLS()).ModuleDataOp(ctx, a.api, raftstore.ModuleDataOpRequest{Op: "put_if_absent", Module: "auth", Key: ""}); !errors.Is(err, domain.ErrModuleDataTooLarge) {
		t.Errorf("oversized/empty ModuleDataOp via nodeapi: %v, want ErrModuleDataTooLarge", err)
	}
}

func TestModuleData_混合クラスタで旧リーダーが404を返すとフォールバックする(t *testing.T) {
	oldLeader := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer oldLeader.Close()

	// Client.ModuleDataOp against old server (404) surfaces domain.ErrUnsupported.
	addr := strings.TrimPrefix(oldLeader.URL, "https://")
	_, err := nodeapi.NewClient(&tls.Config{InsecureSkipVerify: true}).ModuleDataOp(ctx, addr, raftstore.ModuleDataOpRequest{Op: "get", Module: "auth", Key: "k"})
	if !errors.Is(err, domain.ErrUnsupported) {
		t.Fatalf("expected domain.ErrUnsupported on 404, got: %v", err)
	}
}

func TestResolveArtifact_メンバ証明書付きでメタデータを取得しエラー種別と404フォールバックを返す(t *testing.T) {
	ca, _ := clusterpki.InitCA(t.TempDir())
	ref := domain.RuntimeRef{Engine: domain.Postgres, Version: "18.5"}
	wantArts := []domain.Artifact{{URL: "https://apt.postgresql.org/a.deb", SHA256: "abc", Size: 12, Ref: ref, Arch: "amd64", Part: 0}}

	var srvErr error
	a := startFull(t, ca, "node-a", &nodeapi.Server{
		ResolveArtifact: func(ctx context.Context, gotRef domain.RuntimeRef, platform string) ([]domain.Artifact, error) {
			if srvErr != nil {
				return nil, srvErr
			}
			if gotRef != ref || platform != "amd64/ubuntu-24.04" {
				return nil, fmt.Errorf("unexpected args: %v %q", gotRef, platform)
			}
			return wantArts, nil
		},
	})
	n, _ := ca.IssueNode(t.TempDir(), "node-b", nil)
	c := nodeapi.NewClient(n.ClientTLS())

	got, err := c.ResolveArtifact(ctx, a.api, ref, "amd64/ubuntu-24.04")
	if err != nil {
		t.Fatalf("ResolveArtifact err = %v", err)
	}
	if len(got) != 1 || got[0] != wantArts[0] {
		t.Fatalf("got = %+v, want %+v", got, wantArts)
	}

	for _, tc := range []error{
		domain.ErrRuntimeNotFound,
		domain.ErrUnsupportedArch,
		domain.ErrUnsupportedDistro,
		domain.ErrSignatureInvalid,
		domain.ErrUpstreamUnreachable,
		domain.ErrDownloadFailed,
	} {
		srvErr = tc
		if _, err := c.ResolveArtifact(ctx, a.api, ref, "amd64/ubuntu-24.04"); !errors.Is(err, tc) {
			t.Errorf("error %v over nodeapi returned %v, want %v", tc, err, tc)
		}
	}

	// Old server without the endpoint returns 404 -> domain.ErrUnsupported.
	srvErr = nil
	old := start(t, ca, "node-old")
	if _, err := c.ResolveArtifact(ctx, old.api, ref, "amd64/ubuntu-24.04"); !errors.Is(err, domain.ErrUnsupported) {
		t.Errorf("old leader 404: got %v, want ErrUnsupported", err)
	}

	// Unknown server error surfaces 500 JSON message; invalid path returns 400.
	srvErr = errors.New("boom")
	if _, err := c.ResolveArtifact(ctx, a.api, ref, "amd64/ubuntu-24.04"); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Errorf("unknown error: %v", err)
	}
	rec := httptest.NewRecorder()
	(&nodeapi.Server{ResolveArtifact: func(context.Context, domain.RuntimeRef, string) ([]domain.Artifact, error) { return nil, nil }}).Handler().
		ServeHTTP(rec, asMember(httptest.NewRequest(http.MethodGet, "/internal/v1/artifacts/invalid/x/meta", nil)))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("invalid ref meta status = %d, want 400", rec.Code)
	}

	// Non-JSON error body and invalid 200 JSON body from peer.
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("platform") {
		case "plain-err":
			http.Error(w, "plain fail", http.StatusBadGateway)
		case "bad-json":
			_, _ = io.WriteString(w, "{bad")
		}
	}))
	defer srv.Close()
	insecure := nodeapi.NewClient(&tls.Config{InsecureSkipVerify: true})
	addr := strings.TrimPrefix(srv.URL, "https://")
	if _, err := insecure.ResolveArtifact(ctx, addr, ref, "plain-err"); err == nil || !strings.Contains(err.Error(), "plain fail") {
		t.Errorf("plain-err: %v", err)
	}
	if _, err := insecure.ResolveArtifact(ctx, addr, ref, "bad-json"); err == nil {
		t.Errorf("bad-json: want error")
	}
	if _, err := c.ResolveArtifact(ctx, "127.0.0.1:1", ref, "amd64"); err == nil {
		t.Errorf("unreachable addr: want error")
	}
}

func TestApply_不正JSONと非メンバーのput_nodeを拒否する(t *testing.T) {
	ca, _ := clusterpki.InitCA(t.TempDir())
	a := start(t, ca, "node-a")
	if err := a.store.Bootstrap([]raft.Server{{ID: "node-a", Address: raft.ServerAddress(a.raft)}}); err != nil {
		t.Fatal(err)
	}
	eventually(t, a.store.IsLeader)

	// Malformed command JSON returns 400.
	rec := httptest.NewRecorder()
	(&nodeapi.Server{Store: a.store}).Handler().ServeHTTP(rec, asMember(httptest.NewRequest(http.MethodPost, "/internal/v1/apply", strings.NewReader("{bad"))))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("bad apply JSON status = %d, want 400", rec.Code)
	}

	// Non-member put_node forwarded to leader returns 404 (surfaced as ErrUnsupported by Forward).
	n, _ := ca.IssueNode(t.TempDir(), "outsider", nil)
	_, err := nodeapi.NewClient(n.ClientTLS()).Forward(ctx, a.api, raftstore.PutNode(domain.Node{Name: "outsider"}))
	if !errors.Is(err, domain.ErrUnsupported) || !strings.Contains(err.Error(), "not a member") {
		t.Errorf("non-member put_node err = %v, want ErrUnsupported (not a member)", err)
	}
}

type fakeApplyStore struct {
	err error
}

func (f *fakeApplyStore) ApplyAt(context.Context, raftstore.Command) (uint64, error) {
	return 0, f.err
}
func (*fakeApplyStore) IsLeader() bool                                     { return true }
func (*fakeApplyStore) Leader() (string, string)                           { return "n1", "127.0.0.1:7071" }
func (*fakeApplyStore) AddNonvoter(string, string) error                   { return nil }
func (*fakeApplyStore) Servers(context.Context) ([]membership.Server, error) { return nil, nil }
func (*fakeApplyStore) JoinSecretHash() string                             { return "" }
func (*fakeApplyStore) JoinSecretExpiresAt() int64                         { return 0 }
func (*fakeApplyStore) SetJoinSecretHash(context.Context, string) error    { return nil }
func (*fakeApplyStore) ConsumeJoinSecret(context.Context, string, time.Time) error {
	return nil
}
func (*fakeApplyStore) GetNode(string) (domain.Node, bool)               { return domain.Node{}, false }
func (*fakeApplyStore) ListNodes(context.Context) ([]domain.Node, error) { return nil, nil }
func (*fakeApplyStore) ModuleDataOp(context.Context, raftstore.ModuleDataOpRequest) (raftstore.ModuleDataOpResponse, error) {
	return raftstore.ModuleDataOpResponse{}, nil
}

func TestOAuthErrors_400と401がreplyとForwardで往復する(t *testing.T) {
	st := &fakeApplyStore{}
	h := (&nodeapi.Server{Store: st}).Handler()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, asMember(r))
	}))
	defer srv.Close()

	c := nodeapi.NewClient(&tls.Config{InsecureSkipVerify: true})
	addr := strings.TrimPrefix(srv.URL, "https://")
	cmd := raftstore.ConsumeOAuthCode("c1")

	for _, tc := range []struct {
		name string
		err  error
		want error
	}{
		{"invalid_grant", fmt.Errorf("%w: stale code", domain.ErrOAuthInvalidGrant), domain.ErrOAuthInvalidGrant},
		{"token_reuse", fmt.Errorf("%w: family revoked", domain.ErrOAuthTokenReuse), domain.ErrOAuthTokenReuse},
	} {
		st.err = tc.err
		_, err := c.Forward(ctx, addr, cmd)
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: got err=%v, want %v", tc.name, err, tc.want)
		}
	}
}
