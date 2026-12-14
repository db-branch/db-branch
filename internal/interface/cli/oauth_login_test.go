package cli_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/db-branch/db-branch/internal/infrastructure/clientcfg"
	"github.com/db-branch/db-branch/internal/infrastructure/keychain"
	"github.com/db-branch/db-branch/internal/interface/cli"
)

func TestLogin_OAuthでPKCE認可しリフレッシュとログアウト失効ができる(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "client.toml")
	osKC := &memSecretBackend{available: true}
	api := newFakeAPI()
	api.answers["GET /v1/capabilities"] = map[string]any{"version": "1.0.0", "node": "node1"}
	api.answers["GET /v1/branches"] = map[string]any{"items": []any{}}

	var (
		seenAuthURL  string
		tokenForms   []url.Values
		revokedToken string
		lastOpts     cli.RemoteOptions
	)
	now := time.Unix(1700000000, 0)

	app := cli.App{
		Version:    "1.0.0",
		ClientOnly: true,
		Stdin:      strings.NewReader(""),
		Stdout:     &bytes.Buffer{},
		Stderr:     &bytes.Buffer{},
		Now:        func() time.Time { return now },
		NewClientStores: func(path string) (cli.ClientConfigStore, cli.SecretStore, error) {
			if path == "" {
				path = cfgPath
			}
			st := keychain.NewWithBackends(osKC, keychain.NewFileBackend(clientcfg.CredentialsPath(path)))
			return cli.FileClientConfigStore(path), st, nil
		},
		ProbeTLS: func(context.Context, string, string, string) (cli.CertSummary, error) {
			return cli.CertSummary{SHA256: "deadbeef"}, nil
		},
		RemoteClient: func(opts cli.RemoteOptions) (cli.Client, error) {
			lastOpts = opts
			return api, nil
		},
		OAuthJSON: func(_ context.Context, opts cli.RemoteOptions, path string, in, out any) error {
			if path != "/oauth/register" {
				t.Fatalf("unexpected OAuthJSON path %q", path)
			}
			m := out.(*map[string]any)
			*m = map[string]any{"client_id": "oc_test123"}
			return nil
		},
		OAuthPostForm: func(_ context.Context, opts cli.RemoteOptions, path string, form url.Values, out any) error {
			switch path {
			case "/oauth/token":
				tokenForms = append(tokenForms, form)
				m := out.(*map[string]any)
				if form.Get("grant_type") == "authorization_code" {
					*m = map[string]any{
						"access_token":  "dbbo_at_1",
						"refresh_token": "dbbr_rt_1",
						"expires_in":    float64(900),
					}
				} else if form.Get("grant_type") == "refresh_token" {
					*m = map[string]any{
						"access_token":  "dbbo_at_2",
						"refresh_token": "dbbr_rt_2",
						"expires_in":    float64(900),
					}
				}
				return nil
			case "/oauth/revoke":
				revokedToken = form.Get("token")
				return nil
			default:
				t.Fatalf("unexpected OAuthPostForm path %q", path)
				return nil
			}
		},
		OpenBrowser: func(raw string) error {
			seenAuthURL = raw
			go func() {
				u, _ := url.Parse(raw)
				cb := u.Query().Get("redirect_uri") + "?code=dbbc_code1&state=" + url.QueryEscape(u.Query().Get("state"))
				resp, err := http.Get(cb) //nolint:noctx
				if err == nil {
					_ = resp.Body.Close()
				}
			}()
			return nil
		},
	}

	if code := app.Run(context.Background(), []string{"login", "--server", "https://db.example.com:7080", "--oauth"}); code != 0 {
		t.Fatalf("oauth login failed with exit %d, stderr=%s", code, app.Stderr.(*bytes.Buffer).String())
	}
	if !strings.Contains(seenAuthURL, "resource="+url.QueryEscape("https://db.example.com:7080/v1")) || !strings.Contains(seenAuthURL, "code_challenge_method=S256") {
		t.Errorf("unexpected authURL: %q", seenAuthURL)
	}
	if len(tokenForms) != 1 || tokenForms[0].Get("grant_type") != "authorization_code" {
		t.Fatalf("expected authorization_code exchange, got %+v", tokenForms)
	}
	if lastOpts.Token != "dbbo_at_1" {
		t.Errorf("lastOpts.Token = %q, want dbbo_at_1", lastOpts.Token)
	}

	// Advance clock near expiry -> next command refreshes transparently.
	now = now.Add(850 * time.Second)
	if code := app.Run(context.Background(), []string{"branch", "list"}); code != 0 {
		t.Fatalf("branch list after refresh failed: %d", code)
	}
	if len(tokenForms) != 2 || tokenForms[1].Get("grant_type") != "refresh_token" || tokenForms[1].Get("refresh_token") != "dbbr_rt_1" {
		t.Fatalf("expected refresh_token exchange, got %+v", tokenForms)
	}
	if lastOpts.Token != "dbbo_at_2" {
		t.Errorf("refreshed Token = %q, want dbbo_at_2", lastOpts.Token)
	}

	// Logout revokes OAuth refresh token on server.
	if code := app.Run(context.Background(), []string{"logout"}); code != 0 {
		t.Fatalf("logout failed: %d", code)
	}
	if revokedToken != "dbbr_rt_2" {
		t.Errorf("revokedToken = %q, want dbbr_rt_2", revokedToken)
	}
}

func TestLogin_OAuthの異常系とフラグ競合を処理する(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "client.toml")
	osKC := &memSecretBackend{available: true}
	var out, errBuf bytes.Buffer

	baseApp := func() cli.App {
		out.Reset()
		errBuf.Reset()
		return cli.App{
			ClientOnly: true, Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errBuf,
			NewClientStores: func(path string) (cli.ClientConfigStore, cli.SecretStore, error) {
				if path == "" {
					path = cfgPath
				}
				return cli.FileClientConfigStore(path), keychain.NewWithBackends(osKC, keychain.NewFileBackend(clientcfg.CredentialsPath(path))), nil
			},
			ProbeTLS: func(context.Context, string, string, string) (cli.CertSummary, error) {
				return cli.CertSummary{SHA256: "deadbeef"}, nil
			},
		}
	}

	// Combining --oauth with --token fails.
	a := baseApp()
	if code := a.Run(context.Background(), []string{"login", "--server", "https://db.example.com:7080", "--oauth", "--token", "dbb_1"}); code == 0 {
		t.Error("expected --oauth + --token failure")
	}

	// Missing OAuth hooks fails cleanly.
	if code := a.Run(context.Background(), []string{"login", "--server", "https://db.example.com:7080", "--oauth"}); code == 0 {
		t.Error("expected failure when OAuth hooks missing")
	}

	// Callback state mismatch / error / no-browser path.
	for _, tc := range []struct {
		name  string
		query string
	}{
		{"access_denied", "?error=access_denied&error_description=user+denied"},
		{"state_mismatch", "?code=c1&state=wrong"},
		{"missing_code", "?state=SAME"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := baseApp()
			a.OAuthJSON = func(_ context.Context, _ cli.RemoteOptions, _ string, _, out any) error {
				m := out.(*map[string]any)
				*m = map[string]any{"client_id": "oc_1"}
				return nil
			}
			a.OAuthPostForm = func(context.Context, cli.RemoteOptions, string, url.Values, any) error { return nil }
			a.OpenBrowser = func(raw string) error {
				go func() {
					u, _ := url.Parse(raw)
					q := tc.query
					if tc.name == "missing_code" {
						q = "?state=" + url.QueryEscape(u.Query().Get("state"))
					}
					resp, err := http.Get(u.Query().Get("redirect_uri") + q) //nolint:noctx
					if err == nil {
						_ = resp.Body.Close()
					}
				}()
				return nil
			}
			if code := a.Run(context.Background(), []string{"login", "--server", "https://db.example.com:7080", "--oauth"}); code == 0 {
				t.Errorf("%s should fail", tc.name)
			}
		})
	}

	// Corrupt stored secret surfaces clean error on resolveRemoteOptions; revoke error warns on logout.
	_, sec, _ := a.NewClientStores(cfgPath)
	_ = cli.FileClientConfigStore(cfgPath).Save(cli.ClientConfigData{
		CurrentProfile: "bad",
		Profiles: map[string]cli.ProfileInfo{
			"bad": {URL: "https://db.example.com:7080"},
		},
	})
	_, _, _ = sec.Save("bad", "oauth1:%%%")
	if code := a.Run(context.Background(), []string{"branch", "list"}); code == 0 {
		t.Error("corrupt stored oauth cred should fail")
	}
	a.OAuthPostForm = func(context.Context, cli.RemoteOptions, string, url.Values, any) error {
		return context.DeadlineExceeded
	}
	_, _, _ = sec.Save("bad", "oauth1:eyJhY2Nlc3NfdG9rZW4iOiJhIiwicmVmcmVzaF90b2tlbiI6InIifQ")
	if code := a.Run(context.Background(), []string{"logout", "--profile", "bad"}); code != 0 || !strings.Contains(errBuf.String(), "failed to revoke") {
		t.Errorf("logout revoke warn = code:%d stderr:%s", code, errBuf.String())
	}

	// Registration error, missing client_id, token exchange error, missing access_token, and refresh failure.
	aErr := baseApp()
	aErr.OAuthJSON = func(context.Context, cli.RemoteOptions, string, any, any) error { return errors.New("dcr down") }
	aErr.OAuthPostForm = func(context.Context, cli.RemoteOptions, string, url.Values, any) error { return nil }
	if code := aErr.Run(context.Background(), []string{"login", "--server", "https://db.example:7080", "--oauth"}); code == 0 {
		t.Error("DCR error should fail")
	}
	aErr.OAuthJSON = func(_ context.Context, _ cli.RemoteOptions, _ string, _, out any) error {
		*out.(*map[string]any) = map[string]any{}
		return nil
	}
	if code := aErr.Run(context.Background(), []string{"login", "--server", "https://db.example:7080", "--oauth"}); code == 0 {
		t.Error("missing client_id should fail")
	}
	aErr.OAuthJSON = func(_ context.Context, _ cli.RemoteOptions, _ string, _, out any) error {
		*out.(*map[string]any) = map[string]any{"client_id": "oc_1"}
		return nil
	}
	aErr.OpenBrowser = func(raw string) error {
		go func() {
			u, _ := url.Parse(raw)
			resp, err := http.Get(u.Query().Get("redirect_uri") + "?code=c1&state=" + url.QueryEscape(u.Query().Get("state"))) //nolint:noctx
			if err == nil {
				_ = resp.Body.Close()
			}
		}()
		return nil
	}
	aErr.OAuthPostForm = func(context.Context, cli.RemoteOptions, string, url.Values, any) error { return errors.New("exchange fail") }
	ctxShort, cancelShort := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancelShort()
	if code := aErr.Run(ctxShort, []string{"login", "--server", "https://db.example:7080", "--oauth", "--no-browser"}); code == 0 {
		t.Error("--no-browser timeout without callback should fail")
	}
	if code := aErr.Run(context.Background(), []string{"login", "--server", "https://db.example:7080", "--oauth"}); code == 0 {
		t.Error("token exchange failure should fail")
	}
	aErr.OAuthPostForm = func(_ context.Context, _ cli.RemoteOptions, _ string, _ url.Values, out any) error {
		*out.(*map[string]any) = map[string]any{}
		return nil
	}
	if code := aErr.Run(context.Background(), []string{"login", "--server", "https://db.example:7080", "--oauth"}); code == 0 {
		t.Error("missing access_token should fail")
	}
	// Refresh error when stored OAuth token expired.
	_, sec2, _ := aErr.NewClientStores(cfgPath)
	_ = cli.FileClientConfigStore(cfgPath).Save(cli.ClientConfigData{
		CurrentProfile: "exp",
		Profiles:       map[string]cli.ProfileInfo{"exp": {URL: "https://db.example:7080"}},
	})
	// {"access_token":"a","refresh_token":"r","client_id":"c","expires_at":100}
	_, _, _ = sec2.Save("exp", "oauth1:eyJhY2Nlc3NfdG9rZW4iOiJhIiwicmVmcmVzaF90b2tlbiI6InIiLCJjbGllbnRfaWQiOiJjIiwiZXhwaXJlc19hdCI6MTAwfQ")
	aErr.OAuthPostForm = func(context.Context, cli.RemoteOptions, string, url.Values, any) error { return errors.New("revoked") }
	if code := aErr.Run(context.Background(), []string{"branch", "list"}); code == 0 {
		t.Error("failed oauth refresh should error cleanly")
	}

	// OpenBrowser error falls back to URL output; invalid JSON / missing access_token / empty revoke covered.
	aErr.OAuthPostForm = func(context.Context, cli.RemoteOptions, string, url.Values, any) error { return nil }
	aErr.OpenBrowser = func(string) error { return errors.New("no display") }
	ctx2, cancel2 := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel2()
	_ = aErr.Run(ctx2, []string{"login", "--server", "https://db.example:7080", "--oauth"})
	if !strings.Contains(errBuf.String(), "Open this URL") {
		t.Errorf("fallback URL message missing: %s", errBuf.String())
	}
	_, _, _ = sec2.Save("exp", "oauth1:e30") // {} missing access_token
	if code := aErr.Run(context.Background(), []string{"branch", "list"}); code == 0 {
		t.Error("missing access_token in stored cred should fail")
	}
	_, _, _ = sec2.Save("exp", "oauth1:bm90LWpzb24") // "not-json"
	if code := aErr.Run(context.Background(), []string{"branch", "list"}); code == 0 {
		t.Error("invalid json stored cred should fail")
	}
}
