package cli

import (
	"context"
	"errors"
	"net/url"
	"testing"
	"time"
)

func TestBrowserOpenArgs_各OSのコマンドを引数組み立てできる(t *testing.T) {
	if _, _, err := browserOpenArgs("darwin", "http://bad"); err == nil {
		t.Error("non-https must be refused")
	}
	for goos, wantBin := range map[string]string{
		"darwin":  "open",
		"linux":   "xdg-open",
		"windows": "rundll32",
	} {
		bin, args, err := browserOpenArgs(goos, "https://db.example/oauth/authorize")
		if err != nil || bin != wantBin || len(args) == 0 {
			t.Errorf("%s = (%q, %v, %v)", goos, bin, args, err)
		}
	}
	if _, _, err := browserOpenArgs("plan9", "https://db.example/oauth/authorize"); err == nil {
		t.Error("unsupported OS should fail")
	}
	if err := openSystemBrowser("http://insecure"); err == nil {
		t.Error("openSystemBrowser http should fail")
	}
}

type errSaveSecretStore struct{}

func (errSaveSecretStore) Save(string, string) (string, string, error) {
	return "", "", errors.New("save locked")
}
func (errSaveSecretStore) Load(string) (string, error) { return "", nil }
func (errSaveSecretStore) Delete(string) error         { return nil }

func TestOAuthHelpers_シークレット保存失敗や空トークン時の境界を扱う(t *testing.T) {
	enc, err := encodeStoredOAuthCred(storedOAuthCred{
		AccessToken: "a", RefreshToken: "r", ClientID: "c", Resource: "https://db/v1", ExpiresAt: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	app := App{
		OAuthPostForm: func(_ context.Context, _ RemoteOptions, _ string, _ url.Values, out any) error {
			*out.(*map[string]any) = map[string]any{"access_token": "a2", "expires_in": float64(60)}
			return nil
		},
	}
	if _, err := app.refreshOAuthToken(context.Background(), errSaveSecretStore{}, "p", RemoteOptions{URL: "https://db"}, enc); err == nil {
		t.Error("expected Save error")
	}
	if _, err := oauthOriginFromURL("bad://"); err == nil {
		t.Error("expected invalid origin error")
	}
	// Empty credential secret returns isOAuth=true without revoking.
	noTok, _ := encodeStoredOAuthCred(storedOAuthCred{AccessToken: "a"})
	app.OAuthPostForm = nil
	if isOAuth, warn := app.revokeStoredOAuth(context.Background(), ProfileInfo{URL: "https://db"}, noTok); !isOAuth || warn != "" {
		t.Errorf("revoke without OAuthPostForm = (%v, %q)", isOAuth, warn)
	}
	if _, _, err := app.runOAuthLogin(context.Background(), RemoteOptions{URL: "bad://"}, false); err == nil {
		t.Error("invalid URL in runOAuthLogin should fail")
	}
	sh, shArgs := shellCommandForOS("windows", "dir")
	if sh != "cmd" || len(shArgs) != 2 {
		t.Errorf("windows shellCommandForOS = (%q, %v)", sh, shArgs)
	}
	// revokeStoredOAuth with missing OAuth tokens returns isOAuth=true without posting.
	app.OAuthPostForm = func(context.Context, RemoteOptions, string, url.Values, any) error {
		t.Fatal("should not post revoke when token fields empty")
		return nil
	}
	emptyCred := storedOAuthPrefix + "eyJhY2Nlc3NfdG9rZW4iOiJhIn0" // AccessToken="a", wait: test cred decode err
	_ = emptyCred
	if isOAuth, warn := app.revokeStoredOAuth(context.Background(), ProfileInfo{URL: "https://db"}, storedOAuthPrefix+"e30"); !isOAuth || warn != "" {
		t.Errorf("corrupt cred revoke = (%v, %q)", isOAuth, warn)
	}
	// Non-expired token returns cached AccessToken without hitting refresh endpoint.
	app.Now = func() (t0 time.Time) { return t0 }
	_ = app.now()
	if got, err := app.refreshOAuthToken(context.Background(), errSaveSecretStore{}, "p", RemoteOptions{URL: "https://db"}, enc); err != nil || got != "a" {
		t.Errorf("non-expired refreshOAuthToken = (%q, %v)", got, err)
	}
}
