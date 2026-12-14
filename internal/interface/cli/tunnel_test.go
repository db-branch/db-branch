package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/db-branch/db-branch/internal/infrastructure/clientcfg"
	"github.com/db-branch/db-branch/internal/infrastructure/keychain"
	"github.com/db-branch/db-branch/internal/interface/cli"
)

type fakeTunnelSession struct {
	mu      sync.Mutex
	addr    string
	closed  bool
	serveCh chan struct{}
	serveFn func(ctx context.Context) error
}

func (f *fakeTunnelSession) Addr() string { return f.addr }

func (f *fakeTunnelSession) Serve(ctx context.Context) error {
	if f.serveFn != nil {
		return f.serveFn(ctx)
	}
	select {
	case <-ctx.Done():
		return nil
	case <-f.serveCh:
		return nil
	}
}

func (f *fakeTunnelSession) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.closed {
		f.closed = true
		close(f.serveCh)
	}
	return nil
}

func (f *fakeTunnelSession) isClosed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

func TestTunnel_ローカル待ち受けとexec環境変数と終了時自動クローズが動作する(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "client.toml")
	osKC := &memSecretBackend{available: true}
	_ = cli.FileClientConfigStore(cfgPath).Save(cli.ClientConfigData{
		CurrentProfile: "prod",
		Profiles:       map[string]cli.ProfileInfo{"prod": {URL: "https://db.example:7080"}},
	})
	_ = osKC.Save("prod", "dbb_secret")

	api := newFakeAPI()
	api.answers["POST /v1/branches/feat-1/tunnels"] = map[string]any{
		"tunnel_id": "tun_123",
		"ticket":    "tik_once",
		"ws_path":   "/v1/branches/feat-1/tunnels/tun_123/connect",
		"engine":    "postgres",
		"host":      "127.0.0.1",
		"database":  "postgres",
		"user":      "postgres",
		"password":  "pgpass",
	}

	var gotDial cli.TunnelDialOptions
	var gotExecName string
	var gotExecArgs []string
	var gotExecEnv []string
	sess := &fakeTunnelSession{addr: "127.0.0.1:15432", serveCh: make(chan struct{})}

	var out, errBuf bytes.Buffer
	app := cli.App{
		ClientOnly: true,
		Stdin:      strings.NewReader(""),
		Stdout:     &out,
		Stderr:     &errBuf,
		NewClientStores: func(string) (cli.ClientConfigStore, cli.SecretStore, error) {
			return cli.FileClientConfigStore(cfgPath), keychain.NewWithBackends(osKC, keychain.NewFileBackend(clientcfg.CredentialsPath(cfgPath))), nil
		},
		RemoteClient: func(cli.RemoteOptions) (cli.Client, error) { return api, nil },
		DialTunnel: func(_ context.Context, opts cli.TunnelDialOptions) (cli.TunnelSession, error) {
			gotDial = opts
			return sess, nil
		},
		ExecCommand: func(name string, args, extraEnv []string, _ io.Reader, _, _ io.Writer) (int, error) {
			if sess.isClosed() {
				t.Error("tunnel closed before exec completed")
			}
			gotExecName, gotExecArgs, gotExecEnv = name, args, extraEnv
			return 0, nil
		},
	}

	code := app.Run(context.Background(), []string{"tunnel", "feat-1", "--local-port", "15432", "--exec", "psql -c 'SELECT 1'"})
	if code != 0 {
		t.Fatalf("tunnel --exec failed: code=%d stderr=%s", code, errBuf.String())
	}
	if !sess.isClosed() {
		t.Error("tunnel was not closed when --exec finished")
	}
	if gotDial.LocalListen != "127.0.0.1:15432" || gotDial.Ticket != "tik_once" || gotDial.WSPath != "/v1/branches/feat-1/tunnels/tun_123/connect" || !gotDial.PostgresTLS {
		t.Errorf("unexpected DialTunnel opts: %+v", gotDial)
	}
	if gotExecName == "" || len(gotExecArgs) < 2 {
		t.Errorf("unexpected ExecCommand call: %s %v", gotExecName, gotExecArgs)
	}
	envStr := strings.Join(gotExecEnv, "\n")
	for _, want := range []string{"DB_HOST=127.0.0.1", "DB_PORT=15432", "DB_USER=postgres", "DB_PASSWORD=pgpass", "PGPORT=15432", "PGPASSWORD=pgpass"} {
		if !strings.Contains(envStr, want) {
			t.Errorf("exec env missing %q in:\n%s", want, envStr)
		}
	}

	// JSON output in foreground wait mode & cancel stops tunnel cleanly.
	out.Reset()
	sess2 := &fakeTunnelSession{addr: "127.0.0.1:25432", serveCh: make(chan struct{})}
	app.DialTunnel = func(context.Context, cli.TunnelDialOptions) (cli.TunnelSession, error) { return sess2, nil }
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if code := app.Run(ctx, []string{"-o", "json", "tunnel", "feat-1"}); code != 0 {
		t.Fatalf("tunnel -o json failed: %d stderr=%s", code, errBuf.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(out.Bytes(), &payload); err != nil || payload["port"] != float64(25432) || payload["tunnel_id"] != "tun_123" {
		t.Errorf("json output = %q (%v)", out.String(), err)
	}

	// Error paths: invalid branch, bad local port, exec non-zero exit code, DialTunnel error.
	if code := app.Run(context.Background(), []string{"tunnel", "BAD_NAME"}); code == 0 {
		t.Error("invalid branch name should fail")
	}
	if code := app.Run(context.Background(), []string{"tunnel", "feat-1", "--local-port", "70000"}); code == 0 {
		t.Error("invalid local-port should fail")
	}
	sess3 := &fakeTunnelSession{addr: "127.0.0.1:35432", serveCh: make(chan struct{})}
	app.DialTunnel = func(context.Context, cli.TunnelDialOptions) (cli.TunnelSession, error) { return sess3, nil }
	app.ExecCommand = func(string, []string, []string, io.Reader, io.Writer, io.Writer) (int, error) { return 7, nil }
	if code := app.Run(context.Background(), []string{"tunnel", "feat-1", "--exec", "exit 7"}); code != 7 {
		t.Errorf("exec exit code = %d, want 7", code)
	}
	app.DialTunnel = func(context.Context, cli.TunnelDialOptions) (cli.TunnelSession, error) {
		return nil, errors.New("ws dial failed")
	}
	if code := app.Run(context.Background(), []string{"tunnel", "feat-1"}); code == 0 {
		t.Error("DialTunnel error should fail")
	}

	// MySQL engine env vars + table output + DialTunnel nil check.
	api.answers["POST /v1/branches/my-1/tunnels"] = map[string]any{
		"tunnel_id": "tun_m", "ticket": "tik_m", "ws_path": "/ws",
		"engine": "mysql", "database": "app", "user": "root", "password": "mpw",
	}
	sessM := &fakeTunnelSession{addr: "127.0.0.1:13306", serveCh: make(chan struct{})}
	app.DialTunnel = func(context.Context, cli.TunnelDialOptions) (cli.TunnelSession, error) { return sessM, nil }
	var myEnv []string
	app.ExecCommand = func(_ string, _ []string, extraEnv []string, _ io.Reader, _, _ io.Writer) (int, error) {
		myEnv = extraEnv
		return 0, nil
	}
	if code := app.Run(context.Background(), []string{"tunnel", "my-1", "--exec", "mysql -e 1"}); code != 0 {
		t.Fatalf("mysql tunnel --exec failed: %d", code)
	}
	if !strings.Contains(strings.Join(myEnv, "\n"), "MYSQL_TCP_PORT=13306") || !strings.Contains(strings.Join(myEnv, "\n"), "MYSQL_PWD=mpw") {
		t.Errorf("mysql env missing expected vars: %v", myEnv)
	}
	// Foreground table output + unexpected Serve end.
	out.Reset()
	sessEnd := &fakeTunnelSession{addr: "127.0.0.1:23306", serveCh: make(chan struct{}), serveFn: func(context.Context) error { return nil }}
	app.DialTunnel = func(context.Context, cli.TunnelDialOptions) (cli.TunnelSession, error) { return sessEnd, nil }
	if code := app.Run(context.Background(), []string{"tunnel", "my-1"}); code != 0 || !strings.Contains(out.String(), "127.0.0.1:23306") {
		t.Errorf("foreground table output = (%d, %q)", code, out.String())
	}
	app.DialTunnel = nil
	if code := app.Run(context.Background(), []string{"tunnel", "my-1"}); code == 0 {
		t.Error("nil DialTunnel should fail")
	}

	// Empty engine fallback & non-empty database & ExecCommand runErr & API POST error.
	sessF := &fakeTunnelSession{addr: "127.0.0.1:24444", serveCh: make(chan struct{})}
	app.DialTunnel = func(context.Context, cli.TunnelDialOptions) (cli.TunnelSession, error) { return sessF, nil }
	api.answers["POST /v1/branches/my-1/tunnels"] = map[string]any{
		"tunnel_id": "tun_e", "ticket": "t", "ws_path": "/w", "database": "mydb", "user": "u", "password": "p",
	}
	app.ExecCommand = func(string, []string, []string, io.Reader, io.Writer, io.Writer) (int, error) {
		return 0, errors.New("spawn failed")
	}
	if code := app.Run(context.Background(), []string{"tunnel", "my-1", "--exec", "true"}); code == 0 {
		t.Error("ExecCommand error should fail")
	}
	api.errors["POST /v1/branches/my-1/tunnels"] = errors.New("feature_not_supported")
	if code := app.Run(context.Background(), []string{"tunnel", "my-1"}); code == 0 {
		t.Error("API POST error should fail")
	}

	// Bad sess.Addr(), resolveRemoteOptions failure, RemoteClient failure, and empty engine URL check.
	delete(api.errors, "POST /v1/branches/my-1/tunnels")
	sessBadAddr := &fakeTunnelSession{addr: "bad-addr", serveCh: make(chan struct{})}
	app.DialTunnel = func(context.Context, cli.TunnelDialOptions) (cli.TunnelSession, error) { return sessBadAddr, nil }
	if code := app.Run(context.Background(), []string{"tunnel", "my-1"}); code == 0 {
		t.Error("bad sess.Addr should fail")
	}
	sessEmptyEng := &fakeTunnelSession{addr: "127.0.0.1:25555", serveCh: make(chan struct{})}
	app.DialTunnel = func(context.Context, cli.TunnelDialOptions) (cli.TunnelSession, error) { return sessEmptyEng, nil }
	ctxE, cancelE := context.WithCancel(context.Background())
	cancelE()
	if code := app.Run(ctxE, []string{"tunnel", "my-1"}); code != 0 {
		t.Errorf("empty engine foreground failed: %d", code)
	}
	app.RemoteClient = func(cli.RemoteOptions) (cli.Client, error) { return nil, errors.New("bad remote") }
	if code := app.Run(context.Background(), []string{"tunnel", "my-1"}); code == 0 {
		t.Error("RemoteClient error should fail")
	}
	app.NewClientStores = nil
	if code := app.Run(context.Background(), []string{"tunnel", "my-1"}); code == 0 {
		t.Error("missing stores should fail")
	}
}
