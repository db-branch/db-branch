package cli_test

import (
	"bytes"
	"context"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/db-branch/db-branch/internal/infrastructure/clientcfg"
	"github.com/db-branch/db-branch/internal/infrastructure/keychain"
	"github.com/db-branch/db-branch/internal/interface/cli"
)

func TestCLI_Tunnelは一時停止中のブランチを起動中表示とともにwakeで起こして接続する(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "client.toml")
	osKC := &memSecretBackend{available: true}
	_ = cli.FileClientConfigStore(cfgPath).Save(cli.ClientConfigData{
		CurrentProfile: "prod",
		Profiles:       map[string]cli.ProfileInfo{"prod": {URL: "https://db.example:7080"}},
	})
	_ = osKC.Save("prod", "dbb_secret")

	api := newFakeAPI()
	api.answers["GET /v1/branches/feat-p"] = map[string]any{"name": "feat-p", "status": "paused", "paused_reason": "idle"}
	api.answers["POST /v1/branches/feat-p/tunnels?wake=true&wake_timeout=2m0s"] = map[string]any{
		"tunnel_id": "tun_wake",
		"ticket":    "tik_wake",
		"ws_path":   "/v1/branches/feat-p/tunnels/tun_wake/connect",
		"engine":    "mysql",
		"database":  "",
		"user":      "_t_abc",
		"password":  "pw",
	}

	sess := &fakeTunnelSession{addr: "127.0.0.1:13306", serveCh: make(chan struct{}), serveFn: func(context.Context) error { return nil }}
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
		DialTunnel:   func(context.Context, cli.TunnelDialOptions) (cli.TunnelSession, error) { return sess, nil },
		ExecCommand:  func(string, []string, []string, io.Reader, io.Writer, io.Writer) (int, error) { return 0, nil },
	}
	if code := app.Run(context.Background(), []string{"tunnel", "feat-p", "--exec", "mysql -e 1"}); code != 0 {
		t.Fatalf("tunnel wake failed: code=%d stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(errBuf.String(), "Starting") {
		t.Errorf("expected Starting notice on stderr, got: %q", errBuf.String())
	}

	// Fallback when GET is unstubbed / branch pauses between GET and POST -> 409 conflict retries with wake=true.
	api2 := newFakeAPI()
	api2.errors["POST /v1/branches/feat-r/tunnels"] = &cli.APIError{Status: 409, Code: "conflict", Message: "branch is not ready"}
	api2.answers["POST /v1/branches/feat-r/tunnels?wake=true&wake_timeout=2m0s"] = map[string]any{
		"tunnel_id": "tun_wake2", "ticket": "t", "ws_path": "/w", "engine": "postgres", "database": "postgres", "user": "u", "password": "p",
	}
	errBuf.Reset()
	app.RemoteClient = func(cli.RemoteOptions) (cli.Client, error) { return api2, nil }
	if code := app.Run(context.Background(), []string{"tunnel", "feat-r", "--exec", "psql -c 1"}); code != 0 {
		t.Fatalf("tunnel 409 fallback wake failed: code=%d stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(errBuf.String(), "Starting") {
		t.Errorf("expected Starting notice on fallback stderr, got: %q", errBuf.String())
	}

	// MaxWakeTimeout (5m) ちょうどは許可される。
	api3 := newFakeAPI()
	api3.answers["GET /v1/branches/feat-5m"] = map[string]any{"name": "feat-5m", "status": "paused"}
	api3.answers["POST /v1/branches/feat-5m/tunnels?wake=true&wake_timeout=5m0s"] = map[string]any{
		"tunnel_id": "tun_5m", "ticket": "t", "ws_path": "/w", "engine": "mysql", "user": "u", "password": "p",
	}
	errBuf.Reset()
	app.RemoteClient = func(cli.RemoteOptions) (cli.Client, error) { return api3, nil }
	if code := app.Run(context.Background(), []string{"tunnel", "feat-5m", "--wake-timeout", "5m", "--exec", "mysql -e 1"}); code != 0 {
		t.Fatalf("tunnel --wake-timeout 5m failed: code=%d stderr=%s", code, errBuf.String())
	}
}

func TestCLI_ConnectDSNBaseBranchAutoPause(t *testing.T) {
	api := newFakeAPI()
	api.answers["GET /v1/branches/dev"] = map[string]any{"name": "dev", "status": "paused", "paused_reason": "idle"}
	api.answers["GET /v1/branches/dev?wake=true&wake_timeout=2m0s"] = map[string]any{
		"name": "dev", "status": "ready", "connection": map[string]any{"host": "127.0.0.1", "port": 40001, "user": "dev"},
	}
	api.answers["GET /v1/branches/dev/dsn?wake=true&wake_timeout=2m0s"] = map[string]any{"dsn": "mysql://dev:pw@127.0.0.1:40001/"}

	code, out, errOut := runAPI(t, api, "connect", "dev", "--wake")
	if code != 0 || !strings.Contains(out, "40001") || !strings.Contains(errOut, "Starting") {
		t.Fatalf("connect --wake = (%d, %q, %q)", code, out, errOut)
	}

	if code, _, _ := runAPI(t, api, "connect", "dev", "--wake", "--wake-timeout", "0s"); code == 0 {
		t.Errorf("connect --wake-timeout 0s should fail")
	}

	code, out, _ = runAPI(t, api, "branch", "dsn", "dev", "--wake")
	if code != 0 || !strings.Contains(out, "mysql://dev:pw@127.0.0.1:40001/") {
		t.Fatalf("branch dsn --wake = (%d, %q)", code, out)
	}
	if code, _, _ := runAPI(t, api, "branch", "dsn", "dev", "--wake", "--wake-timeout", "-1s"); code == 0 {
		t.Errorf("branch dsn --wake-timeout -1s should fail")
	}
	if code, _, _ := runAPI(t, api, "tunnel", "dev", "--wake-timeout", "0s"); code == 0 {
		t.Errorf("tunnel --wake-timeout 0s should fail")
	}

	// Server MaxWakeTimeout (5m) を超える値は API を叩く前に CLI で分かるエラーを返し、5m 境界は通す。
	for _, args := range [][]string{
		{"connect", "dev", "--wake", "--wake-timeout", "6m"},
		{"branch", "dsn", "dev", "--wake", "--wake-timeout", "6m"},
		{"tunnel", "dev", "--wake-timeout", "6m"},
	} {
		apiOver := newFakeAPI()
		code, _, errMsg := runAPI(t, apiOver, args...)
		if code == 0 || !strings.Contains(errMsg, "5m0s") || len(apiOver.requests) != 0 {
			t.Errorf("%v over MaxWakeTimeout: code=%d err=%q requests=%v", args, code, errMsg, apiOver.requests)
		}
	}
	api.answers["GET /v1/branches/dev?wake=true&wake_timeout=5m0s"] = map[string]any{
		"name": "dev", "status": "ready", "connection": map[string]any{"host": "127.0.0.1", "port": 40001, "user": "dev"},
	}
	api.answers["GET /v1/branches/dev/dsn?wake=true&wake_timeout=5m0s"] = map[string]any{"dsn": "mysql://dev:pw@127.0.0.1:40001/"}
	if code, out, errMsg := runAPI(t, api, "connect", "dev", "--wake", "--wake-timeout", "5m"); code != 0 || !strings.Contains(out, "40001") {
		t.Errorf("connect --wake-timeout 5m = (%d, %q, %q)", code, out, errMsg)
	}
	if code, out, errMsg := runAPI(t, api, "branch", "dsn", "dev", "--wake", "--wake-timeout", "5m"); code != 0 || !strings.Contains(out, "mysql://") {
		t.Errorf("branch dsn --wake-timeout 5m = (%d, %q, %q)", code, out, errMsg)
	}

	api.answers["GET /v1/branches/dev-show"] = map[string]any{
		"name": "dev-show", "base": "prod", "snapshot": "s1", "runtime": "mysql@8.4",
		"status": "paused", "paused_reason": "idle", "last_connected_at": "2026-11-09T12:15:00Z",
		"connection": map[string]any{"host": "127.0.0.1", "port": 40001, "user": "dev"},
	}
	code, out, _ = runAPI(t, api, "branch", "show", "dev-show")
	if code != 0 || !strings.Contains(out, "Paused reason:") || !strings.Contains(out, "Last connected:") {
		t.Fatalf("branch show missing pause info: (%d, %q)", code, out)
	}

	api.answers["PATCH /v1/branches/dev"] = map[string]any{"name": "dev", "status": "ready", "idle_pause": "45m0s"}
	code, out, _ = runAPI(t, api, "branch", "auto-pause", "dev", "--idle-pause", "45m")
	if code != 0 || !strings.Contains(out, "45m0s") {
		t.Fatalf("branch auto-pause = (%d, %q)", code, out)
	}
	code, out, _ = runAPI(t, api, "branch", "auto-pause", "dev")
	if code != 0 || !strings.Contains(out, "inherit") {
		t.Fatalf("branch auto-pause get = (%d, %q)", code, out)
	}
	code, out, _ = runAPI(t, api, "branch", "auto-pause", "dev", "--idle-pause", "inherit", "-o", "json")
	if code != 0 || !strings.Contains(out, "\"status\"") {
		t.Fatalf("branch auto-pause json = (%d, %q)", code, out)
	}
	if code, _, _ := runAPI(t, api, "branch", "auto-pause", "dev", "--idle-pause", "bogus"); code == 0 {
		t.Errorf("branch auto-pause bogus should fail")
	}

	api.answers["GET /v1/bases/prod"] = map[string]any{"name": "prod", "status": "ready", "idle_pause": "2h0m0s"}
	api.answers["PATCH /v1/bases/prod"] = map[string]any{"name": "prod", "status": "ready", "idle_pause": "off"}
	code, out, _ = runAPI(t, api, "base", "auto-pause", "prod")
	if code != 0 || !strings.Contains(out, "2h0m0s") {
		t.Fatalf("base auto-pause show = (%d, %q)", code, out)
	}
	code, out, _ = runAPI(t, api, "base", "auto-pause", "prod", "--idle-pause", "off")
	if code != 0 || !strings.Contains(out, "off") {
		t.Fatalf("base auto-pause off = (%d, %q)", code, out)
	}
	if code, _, _ := runAPI(t, api, "base", "auto-pause", "prod", "--idle-pause", "bogus"); code == 0 {
		t.Errorf("base auto-pause bogus should fail")
	}

	api.answers["POST /v1/branches"] = accepted("op_ap", "branch.create")
	api.opStates = []map[string]any{{"id": "op_ap", "state": "succeeded"}}
	api.answers["GET /v1/branches/ap"] = map[string]any{"name": "ap", "status": "ready", "idle_pause": "30m0s"}
	code, out, _ = runAPI(t, api, "branch", "create", "ap", "--base", "prod", "--idle-pause", "30m")
	if code != 0 {
		t.Fatalf("branch create --idle-pause = %d (%s)", code, out)
	}
	if body, ok := api.bodies["POST /v1/branches"].(map[string]any); !ok || body["idle_pause"] != "30m" {
		t.Fatalf("create body = %v", api.bodies["POST /v1/branches"])
	}

	api.answers["POST /v1/branches/ap/fork"] = accepted("op_fk", "branch.fork")
	api.opStates = []map[string]any{{"id": "op_fk", "state": "succeeded"}}
	api.answers["GET /v1/branches/ap2"] = map[string]any{"name": "ap2", "status": "ready", "idle_pause": "15m0s"}
	code, out, _ = runAPI(t, api, "branch", "fork", "ap", "ap2", "--idle-pause", "15m")
	if code != 0 {
		t.Fatalf("branch fork --idle-pause = %d (%s)", code, out)
	}
	if body, ok := api.bodies["POST /v1/branches/ap/fork"].(map[string]any); !ok || body["idle_pause"] != "15m" {
		t.Fatalf("fork body = %v", api.bodies["POST /v1/branches/ap/fork"])
	}
}
