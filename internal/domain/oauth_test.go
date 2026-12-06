package domain

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"testing"
	"time"
)

func TestProtocolMCPOAuth_プロトコル38が予約されている(t *testing.T) {
	if ProtocolMCPOAuth != 38 {
		t.Fatalf("ProtocolMCPOAuth = %d, want 38", ProtocolMCPOAuth)
	}
}

func TestValidateOAuthRedirectURI_HTTPSとポート付きLoopbackだけを許す(t *testing.T) {
	valid := []struct {
		uri  string
		host string
	}{
		{"https://claude.ai/api/mcp/auth_callback", "claude.ai"},
		{"https://app.example.com:8443/cb?x=1", "app.example.com:8443"},
		{"http://127.0.0.1:54321/callback", "127.0.0.1:54321"},
		{"http://localhost:8080/oauth/cb", "localhost:8080"},
		{"http://[::1]:50000/callback", "[::1]:50000"},
	}
	for _, tc := range valid {
		host, err := ValidateOAuthRedirectURI(tc.uri)
		if err != nil {
			t.Errorf("ValidateOAuthRedirectURI(%q) unexpected error: %v", tc.uri, err)
		}
		if host != tc.host {
			t.Errorf("ValidateOAuthRedirectURI(%q) host = %q, want %q", tc.uri, host, tc.host)
		}
	}

	invalid := []string{
		"",
		"http://example.com/callback",
		"http://127.0.0.1/callback",
		"http://localhost/callback",
		"http://[::1]/callback",
		"http://127.0.0.1:0/callback",
		"http://127.0.0.1:99999/callback",
		"https://user:pass@example.com/cb",
		"https://example.com/cb#frag",
		"javascript:alert(1)",
		"https://example.com/cb\n",
		"https://example.com/cb space",
		"https://",
	}
	for _, u := range invalid {
		if _, err := ValidateOAuthRedirectURI(u); err == nil {
			t.Errorf("ValidateOAuthRedirectURI(%q) succeeded, want error", u)
		}
	}
}

func TestValidateOAuthPKCES256_S256のチャレンジとベリファイヤを検証する(t *testing.T) {
	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	if !ValidateOAuthPKCEChallenge(challenge) {
		t.Fatalf("expected valid challenge %q", challenge)
	}
	if !VerifyOAuthPKCES256(challenge, verifier) {
		t.Fatalf("expected PKCE S256 verification to succeed")
	}
	if VerifyOAuthPKCES256(challenge, verifier+"x") {
		t.Error("wrong verifier must fail")
	}
	if VerifyOAuthPKCES256(challenge, "short") {
		t.Error("short verifier must fail")
	}
	if VerifyOAuthPKCES256(challenge, verifier+"!") {
		t.Error("invalid verifier chars must fail")
	}
	if ValidateOAuthPKCEChallenge("not-43-chars") {
		t.Error("short challenge must fail")
	}
	if ValidateOAuthPKCEChallenge("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=") {
		t.Error("padded challenge must fail")
	}
}

func TestValidatePublicOrigin_HTTPSオリジンのみ許可する(t *testing.T) {
	okCases := map[string]string{
		"":                             "",
		"https://mcp.example.com":      "https://mcp.example.com",
		"https://mcp.example.com/":     "https://mcp.example.com",
		"https://10.0.0.100:7080":      "https://10.0.0.100:7080",
		"  https://db.corp.local:8443 ": "https://db.corp.local:8443",
	}
	for in, want := range okCases {
		got, err := ValidatePublicOrigin(in)
		if err != nil {
			t.Errorf("ValidatePublicOrigin(%q): %v", in, err)
		}
		if got != want {
			t.Errorf("ValidatePublicOrigin(%q) = %q, want %q", in, got, want)
		}
	}

	badCases := []string{
		"http://mcp.example.com",
		"https://mcp.example.com/v1/mcp",
		"https://mcp.example.com?a=1",
		"https://mcp.example.com#f",
		"https://user@mcp.example.com",
		"https://",
		"not-a-url",
	}
	for _, in := range badCases {
		if _, err := ValidatePublicOrigin(in); err == nil {
			t.Errorf("ValidatePublicOrigin(%q) succeeded, want error", in)
		}
	}
}

func TestSanitizeOAuthClientName_制御文字を落とし空なら既定値にする(t *testing.T) {
	if got := SanitizeOAuthClientName("  Claude\x00 Code\n "); got != "Claude Code" {
		t.Errorf("got %q", got)
	}
	if got := SanitizeOAuthClientName("   \x1b "); got != "MCP Client" {
		t.Errorf("empty fallback got %q", got)
	}
	long := "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_1234567890"
	if got := SanitizeOAuthClientName(long); len(got) != 64 {
		t.Errorf("len = %d, want 64", len(got))
	}
}

func TestOAuthModels_Cloneはスライスを独立コピーする(t *testing.T) {
	c := OAuthClient{ID: "oc_1", RedirectURIs: []string{"https://a.example/cb"}}
	cc := c.Clone()
	cc.RedirectURIs[0] = "https://b.example/cb"
	if c.RedirectURIs[0] != "https://a.example/cb" {
		t.Error("client RedirectURIs mutated")
	}

	code := OAuthCode{ID: "ocd_1", OwnerRoles: []string{"developer"}}
	code2 := code.Clone()
	code2.OwnerRoles[0] = "viewer"
	if code.OwnerRoles[0] != "developer" {
		t.Error("code OwnerRoles mutated")
	}

	g := OAuthGrant{ID: "oa_1", OwnerRoles: []string{"developer"}}
	g2 := g.Clone()
	g2.OwnerRoles[0] = "viewer"
	if g.OwnerRoles[0] != "developer" {
		t.Error("grant OwnerRoles mutated")
	}
}

func TestApplyOAuthRotate_期限切れと猶予と再利用を処理する(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	if _, err := ApplyOAuthRotate(nil, OAuthRotateRequest{ID: "oa_1", Now: now}); !errors.Is(err, ErrOAuthInvalidGrant) {
		t.Errorf("nil map = %v", err)
	}
	grants := map[string]OAuthGrant{
		"oa_1": {ID: "oa_1", RefreshHash: "rh1", RefreshExpiresAt: now.Add(time.Hour)},
		"oa_2": {ID: "oa_2", RefreshHash: "rh2", RefreshExpiresAt: now.Add(-time.Minute)},
	}
	if _, err := ApplyOAuthRotate(grants, OAuthRotateRequest{ID: "oa_2", PresentedHash: "rh2", Now: now}); !errors.Is(err, ErrOAuthInvalidGrant) {
		t.Errorf("expired = %v", err)
	}
	got, err := ApplyOAuthRotate(grants, OAuthRotateRequest{
		ID: "oa_1", PresentedHash: "rh1", NewAccessHash: "ah2", NewAccessExp: now.Add(time.Hour),
		NewRefreshHash: "rh2", NewRefreshExp: now.Add(2 * time.Hour), Now: now, Grace: 30 * time.Second,
	})
	if err != nil || got.RefreshHash != "rh2" || got.PrevRefreshHash != "rh1" {
		t.Fatalf("rotate = %+v, %v", got, err)
	}
	if _, err := ApplyOAuthRotate(grants, OAuthRotateRequest{
		ID: "oa_1", PresentedHash: "rh1", Now: now.Add(10 * time.Second), Grace: 30 * time.Second,
	}); !errors.Is(err, ErrOAuthInvalidGrant) {
		t.Errorf("grace = %v", err)
	}
	if _, err := ApplyOAuthRotate(grants, OAuthRotateRequest{
		ID: "oa_1", PresentedHash: "rh1", Now: now.Add(31 * time.Second), Grace: 30 * time.Second,
	}); !errors.Is(err, ErrOAuthTokenReuse) {
		t.Errorf("reuse = %v", err)
	}
	if _, exists := grants["oa_1"]; exists {
		t.Error("oa_1 should have been deleted on reuse")
	}
}
