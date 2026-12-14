package nodeapi_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/db-branch/db-branch/internal/infrastructure/clusterpki"
	"github.com/db-branch/db-branch/internal/interface/nodeapi"
)

func TestUpgradeProxy_mTLS越しにHTTP1_1のWebSocketアップグレードとヘッダを中継する(t *testing.T) {
	ca, err := clusterpki.InitCA(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var gotForwarded, gotPrincipal string
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotForwarded = r.Header.Get("X-Db-Branch-Forwarded")
		gotPrincipal = r.Header.Get("X-Db-Branch-Principal")
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			t.Errorf("target Accept: %v", err)
			return
		}
		defer ws.CloseNow()
		typ, msg, err := ws.Read(r.Context())
		if err != nil {
			return
		}
		_ = ws.Write(r.Context(), typ, append([]byte("pong:"), msg...))
		_ = ws.Close(websocket.StatusNormalClosure, "done")
	})

	a := startWithAPI(t, ca, "node-a", api)
	nodeB, err := ca.IssueNode(t.TempDir(), "node-b", nil)
	if err != nil {
		t.Fatal(err)
	}
	upgradeProxy := nodeapi.NewClient(nodeB.ClientTLS()).UpgradeProxy(a.api)

	edge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("X-Db-Branch-Forwarded", "node-b")
		r.Header.Set("X-Db-Branch-Principal", `{"id":"user:alice","roles":["developer"]}`)
		upgradeProxy.ServeHTTP(w, r)
	}))
	defer edge.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsURL := "ws" + edge.URL[len("http"):] + "/v1/branches/feat/tunnels/tun_1/connect"
	c, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("Dial through UpgradeProxy = %v", err)
	}
	defer c.CloseNow()

	if err := c.Write(ctx, websocket.MessageBinary, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	_, got, err := c.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "pong:hello" {
		t.Errorf("got = %q, want pong:hello", got)
	}
	if gotForwarded != "node-b" || gotPrincipal == "" {
		t.Errorf("forwarded headers lost: forwarded=%q principal=%q", gotForwarded, gotPrincipal)
	}
}
