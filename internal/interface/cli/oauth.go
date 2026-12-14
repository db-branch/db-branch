package cli

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

const storedOAuthPrefix = "oauth1:"

type storedOAuthCred struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ClientID     string `json:"client_id"`
	Resource     string `json:"resource,omitempty"`
	ExpiresAt    int64  `json:"expires_at,omitempty"`
}

func encodeStoredOAuthCred(c storedOAuthCred) (string, error) {
	b, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	return storedOAuthPrefix + base64.RawURLEncoding.EncodeToString(b), nil
}

func decodeStoredOAuthCred(raw string) (storedOAuthCred, bool, error) {
	if !strings.HasPrefix(raw, storedOAuthPrefix) {
		return storedOAuthCred{}, false, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(raw, storedOAuthPrefix))
	if err != nil {
		return storedOAuthCred{}, true, fmt.Errorf("invalid stored oauth credentials: %w", err)
	}
	var cred storedOAuthCred
	if err := json.Unmarshal(b, &cred); err != nil {
		return storedOAuthCred{}, true, fmt.Errorf("decode stored oauth credentials: %w", err)
	}
	if cred.AccessToken == "" {
		return storedOAuthCred{}, true, errors.New("stored oauth credentials missing access_token")
	}
	return cred, true, nil
}

func (a *App) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

func generatePKCE() (verifier, challenge string, err error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", "", err
	}
	verifier = base64.RawURLEncoding.EncodeToString(buf)
	sum := sha256.Sum256([]byte(verifier))
	challenge = base64.RawURLEncoding.EncodeToString(sum[:])
	return verifier, challenge, nil
}

func generateRandomHex(nBytes int) (string, error) {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func oauthOriginFromURL(rawURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("invalid server URL %q", rawURL)
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host), nil
}

type oauthCallbackResult struct {
	code string
	err  error
}

func startOAuthCallbackServer(expectedState string) (redirectURI string, resCh <-chan oauthCallbackResult, shutdown func(), err error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, nil, fmt.Errorf("listen loopback callback: %w", err)
	}
	tcpAddr := ln.Addr().(*net.TCPAddr)
	redirectURI = fmt.Sprintf("http://127.0.0.1:%d/callback", tcpAddr.Port)
	ch := make(chan oauthCallbackResult, 1)

	mux := http.NewServeMux()
	mux.HandleFunc("/callback", oauthCallbackHandler(expectedState, ch))

	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		_ = srv.Serve(ln)
	}()
	return redirectURI, ch, func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}, nil
}

func oauthCallbackHandler(expectedState string, ch chan<- oauthCallbackResult) http.HandlerFunc {
	sendResult := func(res oauthCallbackResult) {
		select {
		case ch <- res:
		default:
		}
	}
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		if errCode := q.Get("error"); errCode != "" {
			desc := firstNonEmpty(q.Get("error_description"), errCode)
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, "<html><body><h3>Authorization failed</h3><p>%s</p></body></html>", html.EscapeString(desc))
			sendResult(oauthCallbackResult{err: fmt.Errorf("oauth authorization failed (%s): %s", errCode, desc)})
			return
		}
		if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(expectedState)) != 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, "<html><body><h3>Invalid state parameter</h3></body></html>")
			sendResult(oauthCallbackResult{err: errors.New("oauth state mismatch")})
			return
		}
		code := q.Get("code")
		if code == "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, "<html><body><h3>Missing authorization code</h3></body></html>")
			sendResult(oauthCallbackResult{err: errors.New("missing authorization code")})
			return
		}
		_, _ = fmt.Fprint(w, "<html><body><h3>Authentication complete</h3><p>You can close this browser tab and return to the terminal.</p></body></html>")
		sendResult(oauthCallbackResult{code: code})
	}
}

func (a *App) openAuthURL(rawURL string, noBrowser bool) {
	if !noBrowser {
		fn := a.OpenBrowser
		if fn == nil {
			fn = openSystemBrowser
		}
		if err := fn(rawURL); err == nil {
			fmt.Fprintf(a.Stderr, "Opened browser for authorization. If it did not open, visit:\n  %s\n", rawURL)
			return
		}
	}
	fmt.Fprintf(a.Stderr, "Open this URL in your browser to authorize:\n  %s\n", rawURL)
}

func browserOpenArgs(goos, rawURL string) (string, []string, error) {
	if !strings.HasPrefix(rawURL, "https://") {
		return "", nil, errors.New("refusing to open non-HTTPS authorization URL")
	}
	switch goos {
	case "darwin":
		return "open", []string{rawURL}, nil
	case "linux":
		return "xdg-open", []string{rawURL}, nil
	case "windows":
		return "rundll32", []string{"url.dll,FileProtocolHandler", rawURL}, nil
	default:
		return "", nil, fmt.Errorf("unsupported OS %q", goos)
	}
}

func openSystemBrowser(rawURL string) error {
	bin, args, err := browserOpenArgs(runtime.GOOS, rawURL)
	if err != nil {
		return err
	}
	return exec.Command(bin, args...).Start()
}

func (a *App) runOAuthLogin(ctx context.Context, opts RemoteOptions, noBrowser bool) (accessToken, encodedSecret string, err error) {
	if a.OAuthJSON == nil || a.OAuthPostForm == nil {
		return "", "", errors.New("OAuth HTTP client is not configured")
	}
	origin, err := oauthOriginFromURL(opts.URL)
	if err != nil {
		return "", "", err
	}
	verifier, challenge, err := generatePKCE()
	if err != nil {
		return "", "", err
	}
	state, err := generateRandomHex(16)
	if err != nil {
		return "", "", err
	}
	redirectURI, resCh, shutdown, err := startOAuthCallbackServer(state)
	if err != nil {
		return "", "", err
	}
	defer shutdown()

	var regOut map[string]any
	if err := a.OAuthJSON(ctx, opts, "/oauth/register", map[string]any{
		"client_name":                "db-branch CLI",
		"redirect_uris":              []string{redirectURI},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	}, &regOut); err != nil {
		return "", "", fmt.Errorf("oauth client registration failed: %w", err)
	}
	clientID, _ := regOut["client_id"].(string)
	if clientID == "" {
		return "", "", errors.New("oauth client registration did not return client_id")
	}

	resource := origin + "/v1"
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"scope":                 {"branches"},
		"resource":              {resource},
		"state":                 {state},
	}
	a.openAuthURL(origin+"/oauth/authorize?"+q.Encode(), noBrowser)

	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	var cb oauthCallbackResult
	select {
	case cb = <-resCh:
	case <-waitCtx.Done():
		return "", "", fmt.Errorf("oauth authorization timed out or cancelled: %w", waitCtx.Err())
	}
	if cb.err != nil {
		return "", "", cb.err
	}

	var tokOut map[string]any
	if err := a.OAuthPostForm(ctx, opts, "/oauth/token", url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {cb.code},
		"client_id":     {clientID},
		"redirect_uri":  {redirectURI},
		"code_verifier": {verifier},
		"resource":      {resource},
	}, &tokOut); err != nil {
		return "", "", fmt.Errorf("oauth token exchange failed: %w", err)
	}
	cred, err := parseOAuthTokenResponse(tokOut, clientID, "", resource, a.now())
	if err != nil {
		return "", "", err
	}
	enc, err := encodeStoredOAuthCred(cred)
	if err != nil {
		return "", "", err
	}
	return cred.AccessToken, enc, nil
}

func parseOAuthTokenResponse(m map[string]any, clientID, prevRefresh, resource string, now time.Time) (storedOAuthCred, error) {
	at, _ := m["access_token"].(string)
	if at == "" {
		return storedOAuthCred{}, errors.New("oauth token response missing access_token")
	}
	rt, _ := m["refresh_token"].(string)
	if rt == "" {
		rt = prevRefresh
	}
	var exp int64
	if sec, ok := m["expires_in"].(float64); ok && sec > 0 {
		exp = now.Add(time.Duration(sec) * time.Second).Unix()
	}
	return storedOAuthCred{
		AccessToken:  at,
		RefreshToken: rt,
		ClientID:     clientID,
		Resource:     resource,
		ExpiresAt:    exp,
	}, nil
}

func (a *App) refreshOAuthToken(ctx context.Context, secStore SecretStore, profName string, opts RemoteOptions, rawSecret string) (string, error) {
	cred, isOAuth, err := decodeStoredOAuthCred(rawSecret)
	if err != nil {
		return "", err
	}
	if !isOAuth {
		return rawSecret, nil
	}
	if cred.RefreshToken == "" || cred.ExpiresAt <= 0 || a.now().Unix() < cred.ExpiresAt-60 || a.OAuthPostForm == nil {
		return cred.AccessToken, nil
	}
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {cred.RefreshToken},
		"client_id":     {cred.ClientID},
	}
	if cred.Resource != "" {
		form.Set("resource", cred.Resource)
	}
	var tokOut map[string]any
	if err := a.OAuthPostForm(ctx, opts, "/oauth/token", form, &tokOut); err != nil {
		return "", fmt.Errorf("oauth token refresh failed (re-run `db-branch login --oauth --profile %s`): %w", profName, err)
	}
	updated, err := parseOAuthTokenResponse(tokOut, cred.ClientID, cred.RefreshToken, cred.Resource, a.now())
	if err != nil {
		return "", err
	}
	enc, err := encodeStoredOAuthCred(updated)
	if err != nil {
		return "", err
	}
	if _, _, err := secStore.Save(profName, enc); err != nil {
		return "", fmt.Errorf("save refreshed oauth token: %w", err)
	}
	return updated.AccessToken, nil
}

func (a *App) revokeStoredOAuth(ctx context.Context, prof ProfileInfo, rawSecret string) (isOAuth bool, warn string) {
	cred, ok, err := decodeStoredOAuthCred(rawSecret)
	if !ok {
		return false, ""
	}
	if err != nil || a.OAuthPostForm == nil || prof.URL == "" {
		return true, ""
	}
	tok := firstNonEmpty(cred.RefreshToken, cred.AccessToken)
	if tok == "" {
		return true, ""
	}
	opts := RemoteOptions{URL: prof.URL, CACert: prof.CACert, PinnedSHA256: prof.TLSSHA256}
	if err := a.OAuthPostForm(ctx, opts, "/oauth/revoke", url.Values{"token": {tok}}, nil); err != nil {
		return true, fmt.Sprintf("failed to revoke server-side OAuth token: %v", err)
	}
	return true, ""
}
