package domain

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// ProtocolMCPOAuth is the cluster protocol from which MCP OAuth 2.1 clients,
// authorization codes, and token grants are replicated via Raft.
const ProtocolMCPOAuth = 38

// PublicOriginSetting is the core setting key for an explicit HTTPS public origin
// (used when db-branch sits behind a reverse proxy or load balancer).
const PublicOriginSetting = "console.public_url"

// OAuth lifetimes, caps, and grace period defaults.
const (
	OAuthCodeTTL          = 60 * time.Second
	OAuthAccessTTL        = time.Hour
	OAuthRefreshTTL       = 30 * 24 * time.Hour
	OAuthGrantMaxLifetime = 90 * 24 * time.Hour
	OAuthRefreshGrace     = 30 * time.Second
	OAuthClientUnusedTTL  = 7 * 24 * time.Hour

	MaxOAuthClients      = 1000
	MaxOAuthCodes        = 10000
	MaxOAuthRedirectURIs = 10
)

var (
	// ErrOAuthInvalidClient indicates an unknown or invalid OAuth client.
	ErrOAuthInvalidClient = errors.New("invalid OAuth client")
	// ErrOAuthInvalidGrant indicates an unknown, expired, or mismatched code or refresh token.
	ErrOAuthInvalidGrant = errors.New("invalid OAuth grant")
	// ErrOAuthTokenReuse indicates a rotated refresh token was replayed outside the grace window.
	ErrOAuthTokenReuse = errors.New("reused OAuth refresh token")
	// ErrOAuthTooManyClients indicates the registered client store has reached capacity.
	ErrOAuthTooManyClients = errors.New("too many OAuth clients registered")
)

// OAuthClient is a dynamically registered public OAuth 2.1 client for MCP.
type OAuthClient struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	RedirectURIs []string  `json:"redirect_uris"`
	CreatedAt    time.Time `json:"created_at"`
	LastUsedAt   time.Time `json:"last_used_at"`
}

// Clone returns a deep copy of c.
func (c OAuthClient) Clone() OAuthClient {
	c.RedirectURIs = append([]string(nil), c.RedirectURIs...)
	return c
}

// OAuthCode is a single-use, short-lived authorization code bound to PKCE S256 and resource.
type OAuthCode struct {
	ID            string    `json:"id"`
	Hash          string    `json:"hash"`
	ClientID      string    `json:"client_id"`
	RedirectURI   string    `json:"redirect_uri"`
	CodeChallenge string    `json:"code_challenge"`
	Scope         string    `json:"scope"`
	Resource      string    `json:"resource"`
	Owner         string    `json:"owner"`
	OwnerName     string    `json:"owner_name,omitempty"`
	OwnerRoles    []string  `json:"owner_roles,omitempty"`
	ExpiresAt     time.Time `json:"expires_at"`
}

// Clone returns a deep copy of c.
func (c OAuthCode) Clone() OAuthCode {
	c.OwnerRoles = append([]string(nil), c.OwnerRoles...)
	return c
}

// OAuthGrant is an authorized MCP OAuth token family holding the active access
// token hash and rotating refresh token hashes.
type OAuthGrant struct {
	ID               string    `json:"id"`
	ClientID         string    `json:"client_id"`
	ClientName       string    `json:"client_name"`
	Owner            string    `json:"owner"`
	OwnerName        string    `json:"owner_name,omitempty"`
	OwnerRoles       []string  `json:"owner_roles,omitempty"`
	Scope            string    `json:"scope"`
	Resource         string    `json:"resource"`
	AccessHash       string    `json:"access_hash"`
	AccessExpiresAt  time.Time `json:"access_expires_at"`
	RefreshHash      string    `json:"refresh_hash"`
	PrevRefreshHash  string    `json:"prev_refresh_hash,omitempty"`
	RotatedAt        time.Time `json:"rotated_at,omitempty"`
	RefreshExpiresAt time.Time `json:"refresh_expires_at"`
	CreatedAt        time.Time `json:"created_at"`
	UpdatedAt        time.Time `json:"updated_at"`
}

// Clone returns a deep copy of g.
func (g OAuthGrant) Clone() OAuthGrant {
	g.OwnerRoles = append([]string(nil), g.OwnerRoles...)
	return g
}

// OAuthRotateRequest holds deterministic inputs for rotating a refresh token in Raft/FileStore.
type OAuthRotateRequest struct {
	ID               string        `json:"id"`
	PresentedHash    string        `json:"presented_hash"`
	NewAccessHash    string        `json:"new_access_hash"`
	NewAccessExp     time.Time     `json:"new_access_exp"`
	NewRefreshHash   string        `json:"new_refresh_hash"`
	NewRefreshExp    time.Time     `json:"new_refresh_exp"`
	Now              time.Time     `json:"now"`
	Grace            time.Duration `json:"grace"`
}

// OAuthStore persists OAuth 2.1 clients, authorization codes, and grants.
type OAuthStore interface {
	ListOAuthClients(ctx context.Context) ([]OAuthClient, error)
	GetOAuthClient(ctx context.Context, id string) (OAuthClient, error)
	PutOAuthClient(ctx context.Context, c OAuthClient) error
	DeleteOAuthClient(ctx context.Context, id string) error

	ListOAuthCodes(ctx context.Context) ([]OAuthCode, error)
	PutOAuthCode(ctx context.Context, c OAuthCode) error
	ConsumeOAuthCode(ctx context.Context, id string) (OAuthCode, error)
	DeleteOAuthCode(ctx context.Context, id string) error

	ListOAuthGrants(ctx context.Context) ([]OAuthGrant, error)
	GetOAuthGrant(ctx context.Context, id string) (OAuthGrant, error)
	PutOAuthGrant(ctx context.Context, g OAuthGrant) error
	RotateOAuthRefresh(ctx context.Context, req OAuthRotateRequest) (OAuthGrant, error)
	DeleteOAuthGrant(ctx context.Context, id string) error
}

// ApplyOAuthRotate performs deterministic refresh token rotation, grace-window
// handling for concurrent retries, and family revocation on stale reuse.
func ApplyOAuthRotate(grants map[string]OAuthGrant, req OAuthRotateRequest) (OAuthGrant, error) {
	if grants == nil {
		return OAuthGrant{}, ErrOAuthInvalidGrant
	}
	g, ok := grants[req.ID]
	if !ok || !req.Now.Before(g.RefreshExpiresAt) {
		return OAuthGrant{}, ErrOAuthInvalidGrant
	}
	if subtle.ConstantTimeCompare([]byte(g.RefreshHash), []byte(req.PresentedHash)) == 1 {
		g.PrevRefreshHash = g.RefreshHash
		g.RotatedAt = req.Now
		g.RefreshHash = req.NewRefreshHash
		g.RefreshExpiresAt = req.NewRefreshExp
		g.AccessHash = req.NewAccessHash
		g.AccessExpiresAt = req.NewAccessExp
		g.UpdatedAt = req.Now
		grants[req.ID] = g.Clone()
		return g.Clone(), nil
	}
	if g.PrevRefreshHash != "" && subtle.ConstantTimeCompare([]byte(g.PrevRefreshHash), []byte(req.PresentedHash)) == 1 && !req.Now.After(g.RotatedAt.Add(req.Grace)) {
		return OAuthGrant{}, ErrOAuthInvalidGrant
	}
	delete(grants, req.ID)
	return OAuthGrant{}, ErrOAuthTokenReuse
}

// ValidateOAuthRedirectURI checks that raw is a valid OAuth 2.1 redirect URI:
// either https://<host>(:<port>)?/... or loopback http://(127.0.0.1|localhost|[::1]):<port>/...,
// with no whitespace, control characters, userinfo, or fragment. Returns u.Host.
func ValidateOAuthRedirectURI(raw string) (string, error) {
	if raw == "" || len(raw) > 2048 || strings.Contains(raw, "#") || hasControlOrSpace(raw) {
		return "", fmt.Errorf("%w: invalid redirect_uri", ErrInvalidRef)
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Host == "" || u.Hostname() == "" {
		return "", fmt.Errorf("%w: invalid redirect_uri", ErrInvalidRef)
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "https":
		if p := u.Port(); p != "" && !validPort(p) {
			return "", fmt.Errorf("%w: invalid redirect_uri port", ErrInvalidRef)
		}
		return u.Host, nil
	case "http":
		if !isLoopbackHostname(u.Hostname()) {
			return "", fmt.Errorf("%w: http redirect_uri requires loopback host", ErrInvalidRef)
		}
		if !validPort(u.Port()) {
			return "", fmt.Errorf("%w: loopback redirect_uri requires a valid port", ErrInvalidRef)
		}
		return u.Host, nil
	default:
		return "", fmt.Errorf("%w: redirect_uri must use https or loopback http", ErrInvalidRef)
	}
}

// ValidatePublicOrigin validates an optional https://<host>(:<port>)? origin setting.
func ValidatePublicOrigin(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if len(s) > 512 || hasControlOrSpace(s) {
		return "", fmt.Errorf("%w: invalid public URL", ErrInvalidRef)
	}
	u, err := url.Parse(s)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.User != nil || u.Host == "" || u.Hostname() == "" ||
		u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", fmt.Errorf("%w: public URL must be an https origin without path, query, or fragment", ErrInvalidRef)
	}
	if p := u.Port(); p != "" && !validPort(p) {
		return "", fmt.Errorf("%w: invalid port in public URL", ErrInvalidRef)
	}
	return "https://" + strings.ToLower(u.Host), nil
}

// SanitizeOAuthClientName strips control characters, trims whitespace, caps at 64 chars,
// and falls back to "MCP Client" when empty.
func SanitizeOAuthClientName(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	s := strings.TrimSpace(b.String())
	if s == "" {
		return "MCP Client"
	}
	runes := []rune(s)
	if len(runes) > 64 {
		return string(runes[:64])
	}
	return s
}

// ValidateOAuthPKCEChallenge reports whether challenge is an unpadded base64url
// encoding of a 32-byte SHA-256 digest (43 chars).
func ValidateOAuthPKCEChallenge(challenge string) bool {
	if len(challenge) != 43 {
		return false
	}
	b, err := base64.RawURLEncoding.DecodeString(challenge)
	return err == nil && len(b) == sha256.Size
}

// VerifyOAuthPKCES256 verifies an RFC 7636 S256 code_verifier against challenge.
func VerifyOAuthPKCES256(challenge, verifier string) bool {
	if !ValidateOAuthPKCEChallenge(challenge) || !validPKCEVerifier(verifier) {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	got := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(got), []byte(challenge)) == 1
}

func validPKCEVerifier(v string) bool {
	if len(v) < 43 || len(v) > 128 {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '-' && c != '.' && c != '_' && c != '~' {
			return false
		}
	}
	return true
}

func isLoopbackHostname(h string) bool {
	return slices.Contains([]string{"127.0.0.1", "localhost", "::1"}, strings.ToLower(h))
}

func validPort(p string) bool {
	if p == "" {
		return false
	}
	n, err := strconv.Atoi(p)
	return err == nil && n >= 1 && n <= 65535
}

func hasControlOrSpace(s string) bool {
	for _, r := range s {
		if r <= 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}
