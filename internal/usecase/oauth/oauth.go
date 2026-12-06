// Package oauth implements the OAuth 2.1 authorization server for MCP clients:
// dynamic client registration (RFC 7591), PKCE S256 authorization codes,
// RFC 8707 resource binding, rotating refresh tokens with reuse detection,
// revocation (RFC 7009), and garbage collection.
package oauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/pkg/ext"
)

// Token and client ID prefixes.
const (
	ClientIDPrefix     = "oc_"
	CodePrefix         = "dbbc_"
	AccessTokenPrefix  = "dbbo_"
	RefreshTokenPrefix = "dbbr_"
	GrantIDPrefix      = "oa_"
)

// MaxSettlers caps concurrent settle waits for newly replicated clients or grants.
const MaxSettlers = 16

// Service manages OAuth 2.1 clients, authorization codes, and grants.
type Service struct {
	Store       domain.OAuthStore
	Clock       func() time.Time
	Settle      time.Duration
	Grace       time.Duration
	CodeTTL     time.Duration
	AccessTTL   time.Duration
	RefreshTTL  time.Duration
	MaxLifetime time.Duration
	MaxClients  int
	MaxCodes    int

	settlers atomic.Int32
}

// RegisterClientInput describes a dynamic client registration request (RFC 7591).
type RegisterClientInput struct {
	ClientName              string
	RedirectURIs            []string
	TokenEndpointAuthMethod string
	GrantTypes              []string
	ResponseTypes           []string
	Scope                   string
}

// IssueCodeInput describes an approved authorization request.
type IssueCodeInput struct {
	Principal     ext.Principal
	ClientID      string
	RedirectURI   string
	CodeChallenge string
	Scope         string
	Resource      string
}

// ExchangeCodeInput describes an authorization_code token request.
type ExchangeCodeInput struct {
	Code         string
	ClientID     string
	RedirectURI  string
	CodeVerifier string
	Resource     string
}

// RefreshInput describes a refresh_token token request.
type RefreshInput struct {
	RefreshToken string
	ClientID     string
	Resource     string
}

// TokenPair is an OAuth 2.1 token response payload.
type TokenPair struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	Scope        string `json:"scope"`
}

func orDefault[T comparable](v, def T) T {
	var zero T
	if v != zero {
		return v
	}
	return def
}

func (s *Service) now() time.Time {
	if s.Clock == nil {
		return time.Now()
	}
	return s.Clock()
}

func (s *Service) codeTTL() time.Duration     { return orDefault(s.CodeTTL, domain.OAuthCodeTTL) }
func (s *Service) accessTTL() time.Duration   { return orDefault(s.AccessTTL, domain.OAuthAccessTTL) }
func (s *Service) refreshTTL() time.Duration  { return orDefault(s.RefreshTTL, domain.OAuthRefreshTTL) }
func (s *Service) maxLifetime() time.Duration { return orDefault(s.MaxLifetime, domain.OAuthGrantMaxLifetime) }
func (s *Service) grace() time.Duration       { return orDefault(s.Grace, domain.OAuthRefreshGrace) }
func (s *Service) maxClients() int            { return orDefault(s.MaxClients, domain.MaxOAuthClients) }
func (s *Service) maxCodes() int              { return orDefault(s.MaxCodes, domain.MaxOAuthCodes) }

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func hashSecret(secret string) string {
	h := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(h[:])
}

func splitPrefixedToken(raw, prefix string) (id, secret string, ok bool) {
	rest, ok := strings.CutPrefix(raw, prefix)
	if !ok {
		return "", "", false
	}
	id, secret, ok = strings.Cut(rest, "_")
	if !ok || id == "" || secret == "" {
		return "", "", false
	}
	return id, secret, true
}

func splitGrantToken(raw, prefix string) (grantID, secret string, ok bool) {
	rest, ok := strings.CutPrefix(raw, prefix)
	if !ok {
		return "", "", false
	}
	// Grant IDs start with "oa_", e.g. dbbo_oa_<hex>_<secret>.
	body, hasOA := strings.CutPrefix(rest, GrantIDPrefix)
	if !hasOA {
		return "", "", false
	}
	idPart, secret, ok := strings.Cut(body, "_")
	if !ok || idPart == "" || secret == "" {
		return "", "", false
	}
	return GrantIDPrefix + idPart, secret, true
}

// NormalizeScope validates and canonicalizes a requested OAuth scope for MCP.
// Empty or "branches" (with optional "offline_access") resolves to "branches".
func NormalizeScope(raw string) (string, error) {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return domain.ScopeBranches, nil
	}
	hasBranches := false
	for _, f := range fields {
		switch f {
		case domain.ScopeBranches:
			hasBranches = true
		case "offline_access":
		default:
			return "", fmt.Errorf("%w: unsupported scope %q", domain.ErrInvalidRef, f)
		}
	}
	if !hasBranches {
		return domain.ScopeBranches, nil
	}
	return domain.ScopeBranches, nil
}

// RegisterClient validates and persists a dynamically registered public MCP client.
func (s *Service) RegisterClient(ctx context.Context, in RegisterClientInput) (domain.OAuthClient, error) {
	if in.TokenEndpointAuthMethod != "" && in.TokenEndpointAuthMethod != "none" {
		return domain.OAuthClient{}, fmt.Errorf("%w: token_endpoint_auth_method must be none", domain.ErrInvalidRef)
	}
	if len(in.RedirectURIs) == 0 || len(in.RedirectURIs) > domain.MaxOAuthRedirectURIs {
		return domain.OAuthClient{}, fmt.Errorf("%w: 1 to %d redirect_uris required", domain.ErrInvalidRef, domain.MaxOAuthRedirectURIs)
	}
	uris := make([]string, 0, len(in.RedirectURIs))
	for _, raw := range in.RedirectURIs {
		if _, err := domain.ValidateOAuthRedirectURI(raw); err != nil {
			return domain.OAuthClient{}, err
		}
		if !slices.Contains(uris, raw) {
			uris = append(uris, raw)
		}
	}
	if err := validateClientGrantTypes(in.GrantTypes); err != nil {
		return domain.OAuthClient{}, err
	}
	if err := validateClientResponseTypes(in.ResponseTypes); err != nil {
		return domain.OAuthClient{}, err
	}
	if in.Scope != "" {
		if _, err := NormalizeScope(in.Scope); err != nil {
			return domain.OAuthClient{}, err
		}
	}
	if err := s.ensureClientCapacity(ctx); err != nil {
		return domain.OAuthClient{}, err
	}
	now := s.now().UTC().Truncate(time.Second)
	c := domain.OAuthClient{
		ID:           ClientIDPrefix + randomHex(8),
		Name:         domain.SanitizeOAuthClientName(in.ClientName),
		RedirectURIs: uris,
		CreatedAt:    now,
		LastUsedAt:   now,
	}
	if err := s.Store.PutOAuthClient(ctx, c); err != nil {
		return domain.OAuthClient{}, err
	}
	return c, nil
}

func validateClientGrantTypes(types []string) error {
	if len(types) == 0 {
		return nil
	}
	hasAuthCode := false
	for _, g := range types {
		switch g {
		case "authorization_code":
			hasAuthCode = true
		case "refresh_token":
		default:
			return fmt.Errorf("%w: unsupported grant_type %q", domain.ErrInvalidRef, g)
		}
	}
	if !hasAuthCode {
		return fmt.Errorf("%w: authorization_code grant_type required", domain.ErrInvalidRef)
	}
	return nil
}

func validateClientResponseTypes(types []string) error {
	if len(types) == 0 {
		return nil
	}
	if !slices.Contains(types, "code") {
		return fmt.Errorf("%w: code response_type required", domain.ErrInvalidRef)
	}
	for _, r := range types {
		if r != "code" {
			return fmt.Errorf("%w: unsupported response_type %q", domain.ErrInvalidRef, r)
		}
	}
	return nil
}

func (s *Service) ensureClientCapacity(ctx context.Context) error {
	clients, err := s.Store.ListOAuthClients(ctx)
	if err != nil {
		return err
	}
	if len(clients) < s.maxClients() {
		return nil
	}
	_, _ = s.sweepUnusedClients(ctx, clients)
	clients, err = s.Store.ListOAuthClients(ctx)
	if err != nil {
		return err
	}
	if len(clients) >= s.maxClients() {
		return domain.ErrOAuthTooManyClients
	}
	return nil
}

// GetClient looks up a registered client by ID, waiting briefly if recently created on another node.
func (s *Service) GetClient(ctx context.Context, clientID string) (domain.OAuthClient, error) {
	if clientID == "" {
		return domain.OAuthClient{}, domain.ErrOAuthInvalidClient
	}
	c, found, err := s.settleLookup(ctx, func() (domain.OAuthClient, bool, error) {
		got, err := s.Store.GetOAuthClient(ctx, clientID)
		if errors.Is(err, domain.ErrNotFound) {
			return domain.OAuthClient{}, false, nil
		}
		if err != nil {
			return domain.OAuthClient{}, false, err
		}
		return got, true, nil
	})
	if err != nil {
		return domain.OAuthClient{}, err
	}
	if !found {
		return domain.OAuthClient{}, domain.ErrOAuthInvalidClient
	}
	return c, nil
}

// IssueCode creates a single-use, short-lived PKCE authorization code for an authenticated user.
func (s *Service) IssueCode(ctx context.Context, in IssueCodeInput) (string, domain.OAuthCode, error) {
	if !isPersonalOwnerAllowed(in.Principal) {
		return "", domain.OAuthCode{}, fmt.Errorf("%w: sign in to the console to authorize MCP", domain.ErrInvalidRef)
	}
	client, err := s.GetClient(ctx, in.ClientID)
	if err != nil {
		return "", domain.OAuthCode{}, err
	}
	if !slices.Contains(client.RedirectURIs, in.RedirectURI) {
		return "", domain.OAuthCode{}, fmt.Errorf("%w: redirect_uri mismatch", domain.ErrOAuthInvalidClient)
	}
	if !domain.ValidateOAuthPKCEChallenge(in.CodeChallenge) {
		return "", domain.OAuthCode{}, fmt.Errorf("%w: invalid PKCE code_challenge", domain.ErrInvalidRef)
	}
	scope, err := NormalizeScope(in.Scope)
	if err != nil {
		return "", domain.OAuthCode{}, err
	}
	if strings.TrimSpace(in.Resource) == "" {
		return "", domain.OAuthCode{}, fmt.Errorf("%w: resource is required", domain.ErrInvalidRef)
	}
	if err := s.ensureCodeCapacity(ctx); err != nil {
		return "", domain.OAuthCode{}, err
	}
	now := s.now().UTC().Truncate(time.Second)
	id, secret := randomHex(6), randomHex(24)
	ownerName := in.Principal.Name
	if ownerName == "" {
		ownerName = in.Principal.ID
	}
	rec := domain.OAuthCode{
		ID:            id,
		Hash:          hashSecret(secret),
		ClientID:      client.ID,
		RedirectURI:   in.RedirectURI,
		CodeChallenge: in.CodeChallenge,
		Scope:         scope,
		Resource:      in.Resource,
		Owner:         in.Principal.ID,
		OwnerName:     ownerName,
		OwnerRoles:    personalRoles(in.Principal.Roles),
		ExpiresAt:     now.Add(s.codeTTL()),
	}
	if err := s.Store.PutOAuthCode(ctx, rec); err != nil {
		return "", domain.OAuthCode{}, err
	}
	client.LastUsedAt = now
	_ = s.Store.PutOAuthClient(ctx, client)
	return CodePrefix + id + "_" + secret, rec, nil
}

func (s *Service) ensureCodeCapacity(ctx context.Context) error {
	codes, err := s.Store.ListOAuthCodes(ctx)
	if err != nil {
		return err
	}
	if len(codes) < s.maxCodes() {
		return nil
	}
	now := s.now()
	for _, c := range codes {
		if !now.Before(c.ExpiresAt) {
			_ = s.Store.DeleteOAuthCode(ctx, c.ID)
		}
	}
	codes, err = s.Store.ListOAuthCodes(ctx)
	if err != nil {
		return err
	}
	if len(codes) >= s.maxCodes() {
		return domain.ErrOAuthTooManyClients
	}
	return nil
}

// ExchangeCode atomically consumes an authorization code, verifies PKCE/redirect/client/resource,
// and issues an access + refresh token pair backed by a new OAuthGrant.
func (s *Service) ExchangeCode(ctx context.Context, in ExchangeCodeInput) (TokenPair, domain.OAuthGrant, error) {
	id, secret, ok := splitPrefixedToken(in.Code, CodePrefix)
	if !ok {
		return TokenPair{}, domain.OAuthGrant{}, domain.ErrOAuthInvalidGrant
	}
	code, err := s.Store.ConsumeOAuthCode(ctx, id)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return TokenPair{}, domain.OAuthGrant{}, domain.ErrOAuthInvalidGrant
		}
		return TokenPair{}, domain.OAuthGrant{}, err
	}
	now := s.now().UTC().Truncate(time.Second)
	if !now.Before(code.ExpiresAt) || subtle.ConstantTimeCompare([]byte(code.Hash), []byte(hashSecret(secret))) != 1 {
		return TokenPair{}, domain.OAuthGrant{}, domain.ErrOAuthInvalidGrant
	}
	if code.ClientID != in.ClientID || code.RedirectURI != in.RedirectURI {
		return TokenPair{}, domain.OAuthGrant{}, domain.ErrOAuthInvalidGrant
	}
	if in.Resource != "" && in.Resource != code.Resource {
		return TokenPair{}, domain.OAuthGrant{}, domain.ErrOAuthInvalidGrant
	}
	if !domain.VerifyOAuthPKCES256(code.CodeChallenge, in.CodeVerifier) {
		return TokenPair{}, domain.OAuthGrant{}, domain.ErrOAuthInvalidGrant
	}
	client, err := s.GetClient(ctx, code.ClientID)
	if err != nil {
		return TokenPair{}, domain.OAuthGrant{}, domain.ErrOAuthInvalidClient
	}
	grantID := GrantIDPrefix + randomHex(6)
	accessSecret, refreshSecret := randomHex(24), randomHex(24)
	grant := domain.OAuthGrant{
		ID:               grantID,
		ClientID:         client.ID,
		ClientName:       client.Name,
		Owner:            code.Owner,
		OwnerName:        code.OwnerName,
		OwnerRoles:       append([]string(nil), code.OwnerRoles...),
		Scope:            code.Scope,
		Resource:         code.Resource,
		AccessHash:       hashSecret(accessSecret),
		AccessExpiresAt:  now.Add(s.accessTTL()),
		RefreshHash:      hashSecret(refreshSecret),
		RefreshExpiresAt: now.Add(s.refreshTTL()),
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if err := s.Store.PutOAuthGrant(ctx, grant); err != nil {
		return TokenPair{}, domain.OAuthGrant{}, err
	}
	client.LastUsedAt = now
	_ = s.Store.PutOAuthClient(ctx, client)
	return TokenPair{
		AccessToken:  AccessTokenPrefix + grantID + "_" + accessSecret,
		RefreshToken: RefreshTokenPrefix + grantID + "_" + refreshSecret,
		TokenType:    "Bearer",
		ExpiresIn:    int(s.accessTTL().Seconds()),
		Scope:        grant.Scope,
	}, grant, nil
}

// Refresh validates and rotates a refresh token. Reusing the immediately previous
// refresh token within Grace returns ErrOAuthInvalidGrant without revoking the
// grant; any stale reuse outside Grace revokes the entire grant and returns
// ErrOAuthTokenReuse.
func (s *Service) Refresh(ctx context.Context, in RefreshInput) (TokenPair, domain.OAuthGrant, error) {
	grantID, secret, ok := splitGrantToken(in.RefreshToken, RefreshTokenPrefix)
	if !ok {
		return TokenPair{}, domain.OAuthGrant{}, domain.ErrOAuthInvalidGrant
	}
	existing, err := s.getGrant(ctx, grantID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return TokenPair{}, domain.OAuthGrant{}, domain.ErrOAuthInvalidGrant
		}
		return TokenPair{}, domain.OAuthGrant{}, err
	}
	if in.ClientID != "" && existing.ClientID != in.ClientID {
		return TokenPair{}, domain.OAuthGrant{}, domain.ErrOAuthInvalidGrant
	}
	if in.Resource != "" && existing.Resource != in.Resource {
		return TokenPair{}, domain.OAuthGrant{}, domain.ErrOAuthInvalidGrant
	}
	now := s.now().UTC().Truncate(time.Second)
	newRefreshExp := now.Add(s.refreshTTL())
	if absCap := existing.CreatedAt.Add(s.maxLifetime()); newRefreshExp.After(absCap) {
		newRefreshExp = absCap
	}
	if !now.Before(newRefreshExp) {
		_ = s.Store.DeleteOAuthGrant(ctx, grantID)
		return TokenPair{}, domain.OAuthGrant{}, domain.ErrOAuthInvalidGrant
	}
	accessSecret, refreshSecret := randomHex(24), randomHex(24)
	updated, err := s.Store.RotateOAuthRefresh(ctx, domain.OAuthRotateRequest{
		ID:             grantID,
		PresentedHash:  hashSecret(secret),
		NewAccessHash:  hashSecret(accessSecret),
		NewAccessExp:   now.Add(s.accessTTL()),
		NewRefreshHash: hashSecret(refreshSecret),
		NewRefreshExp:  newRefreshExp,
		Now:            now,
		Grace:          s.grace(),
	})
	if err != nil {
		return TokenPair{}, domain.OAuthGrant{}, err
	}
	return TokenPair{
		AccessToken:  AccessTokenPrefix + grantID + "_" + accessSecret,
		RefreshToken: RefreshTokenPrefix + grantID + "_" + refreshSecret,
		TokenType:    "Bearer",
		ExpiresIn:    int(s.accessTTL().Seconds()),
		Scope:        updated.Scope,
	}, updated, nil
}

// AuthenticateAccessToken verifies a dbbo_ access token and returns the acting
// principal (without admin/base/team/scope escalation) and its grant.
func (s *Service) AuthenticateAccessToken(ctx context.Context, rawToken string) (ext.Principal, domain.OAuthGrant, error) {
	grantID, secret, ok := splitGrantToken(rawToken, AccessTokenPrefix)
	if !ok {
		return ext.Principal{}, domain.OAuthGrant{}, ext.ErrUnauthenticated
	}
	g, err := s.getGrant(ctx, grantID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return ext.Principal{}, domain.OAuthGrant{}, fmt.Errorf("%w: unknown token", ext.ErrUnauthenticated)
		}
		return ext.Principal{}, domain.OAuthGrant{}, err
	}
	if subtle.ConstantTimeCompare([]byte(g.AccessHash), []byte(hashSecret(secret))) != 1 {
		return ext.Principal{}, domain.OAuthGrant{}, fmt.Errorf("%w: unknown token", ext.ErrUnauthenticated)
	}
	now := s.now()
	if !now.Before(g.AccessExpiresAt) || !now.Before(g.RefreshExpiresAt) {
		return ext.Principal{}, domain.OAuthGrant{}, fmt.Errorf("%w: token expired", ext.ErrUnauthenticated)
	}
	roles := append([]string{"scope:" + g.Scope}, personalRoles(g.OwnerRoles)...)
	return ext.Principal{ID: g.Owner, Name: g.OwnerName, Roles: roles}, g, nil
}

// RevokeToken revokes the grant identified by an access or refresh token if its secret verifies.
func (s *Service) RevokeToken(ctx context.Context, rawToken string) (grantID, owner string, revoked bool, err error) {
	var secret string
	var isAccess bool
	if id, sec, ok := splitGrantToken(rawToken, AccessTokenPrefix); ok {
		grantID, secret, isAccess = id, sec, true
	} else if id, sec, ok := splitGrantToken(rawToken, RefreshTokenPrefix); ok {
		grantID, secret, isAccess = id, sec, false
	} else {
		return "", "", false, nil
	}
	g, err := s.getGrant(ctx, grantID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return "", "", false, nil
		}
		return "", "", false, err
	}
	wantHash := g.RefreshHash
	if isAccess {
		wantHash = g.AccessHash
	}
	if subtle.ConstantTimeCompare([]byte(wantHash), []byte(hashSecret(secret))) != 1 {
		return "", "", false, nil
	}
	if err := s.Store.DeleteOAuthGrant(ctx, g.ID); err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return "", "", false, nil
		}
		return "", "", false, err
	}
	return g.ID, g.Owner, true, nil
}

// ListOwnedGrants returns the OAuth grants owned by owner, sorted by creation time.
func (s *Service) ListOwnedGrants(ctx context.Context, owner string) ([]domain.OAuthGrant, error) {
	all, err := s.Store.ListOAuthGrants(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]domain.OAuthGrant, 0)
	for _, g := range all {
		if g.Owner == owner {
			out = append(out, g)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// RevokeOwnedGrant deletes an owned OAuth grant (ErrNotFound if missing or owned by someone else).
func (s *Service) RevokeOwnedGrant(ctx context.Context, owner, id string) error {
	g, err := s.Store.GetOAuthGrant(ctx, id)
	if err != nil {
		return err
	}
	if g.Owner != owner {
		return fmt.Errorf("token %s: %w", id, domain.ErrNotFound)
	}
	return s.Store.DeleteOAuthGrant(ctx, id)
}

// RevokeByOwner deletes every OAuth grant and pending code belonging to owner.
func (s *Service) RevokeByOwner(ctx context.Context, owner string) error {
	if owner == "" {
		return nil
	}
	var errs []error
	if grants, err := s.Store.ListOAuthGrants(ctx); err != nil {
		errs = append(errs, err)
	} else {
		for _, g := range grants {
			if ownerMatches(g.Owner, owner) {
				if derr := s.Store.DeleteOAuthGrant(ctx, g.ID); derr != nil && !errors.Is(derr, domain.ErrNotFound) {
					errs = append(errs, derr)
				}
			}
		}
	}
	if codes, err := s.Store.ListOAuthCodes(ctx); err != nil {
		errs = append(errs, err)
	} else {
		for _, c := range codes {
			if ownerMatches(c.Owner, owner) {
				if derr := s.Store.DeleteOAuthCode(ctx, c.ID); derr != nil && !errors.Is(derr, domain.ErrNotFound) {
					errs = append(errs, derr)
				}
			}
		}
	}
	return errors.Join(errs...)
}

// SweepExpired removes expired authorization codes, expired grants, and stale unused clients.
func (s *Service) SweepExpired(ctx context.Context) (int, error) {
	now := s.now()
	var deleted int
	var errs []error
	if codes, err := s.Store.ListOAuthCodes(ctx); err != nil {
		errs = append(errs, err)
	} else {
		for _, c := range codes {
			if !now.Before(c.ExpiresAt) {
				if derr := s.Store.DeleteOAuthCode(ctx, c.ID); derr != nil && !errors.Is(derr, domain.ErrNotFound) {
					errs = append(errs, derr)
				} else if derr == nil {
					deleted++
				}
			}
		}
	}
	if grants, err := s.Store.ListOAuthGrants(ctx); err != nil {
		errs = append(errs, err)
	} else {
		for _, g := range grants {
			if !now.Before(g.RefreshExpiresAt) {
				if derr := s.Store.DeleteOAuthGrant(ctx, g.ID); derr != nil && !errors.Is(derr, domain.ErrNotFound) {
					errs = append(errs, derr)
				} else if derr == nil {
					deleted++
				}
			}
		}
	}
	if clients, err := s.Store.ListOAuthClients(ctx); err != nil {
		errs = append(errs, err)
	} else {
		n, serr := s.sweepUnusedClients(ctx, clients)
		deleted += n
		if serr != nil {
			errs = append(errs, serr)
		}
	}
	return deleted, errors.Join(errs...)
}

func (s *Service) sweepUnusedClients(ctx context.Context, clients []domain.OAuthClient) (int, error) {
	grants, err := s.Store.ListOAuthGrants(ctx)
	if err != nil {
		return 0, err
	}
	active := make(map[string]bool, len(grants))
	for _, g := range grants {
		active[g.ClientID] = true
	}
	now := s.now()
	var deleted int
	var errs []error
	for _, c := range clients {
		if active[c.ID] {
			continue
		}
		if !now.Before(c.LastUsedAt.Add(domain.OAuthClientUnusedTTL)) {
			if derr := s.Store.DeleteOAuthClient(ctx, c.ID); derr != nil && !errors.Is(derr, domain.ErrNotFound) {
				errs = append(errs, derr)
			} else if derr == nil {
				deleted++
			}
		}
	}
	return deleted, errors.Join(errs...)
}

func (s *Service) getGrant(ctx context.Context, id string) (domain.OAuthGrant, error) {
	g, found, err := s.settleLookup(ctx, func() (domain.OAuthGrant, bool, error) {
		got, err := s.Store.GetOAuthGrant(ctx, id)
		if errors.Is(err, domain.ErrNotFound) {
			return domain.OAuthGrant{}, false, nil
		}
		if err != nil {
			return domain.OAuthGrant{}, false, err
		}
		return got, true, nil
	})
	if err != nil {
		return domain.OAuthGrant{}, err
	}
	if !found {
		return domain.OAuthGrant{}, domain.ErrNotFound
	}
	return g, nil
}

func (s *Service) settleLookup[T any](ctx context.Context, get func() (T, bool, error)) (T, bool, error) {
	var zero T
	deadline := time.Now().Add(s.Settle)
	waiting := false
	defer func() {
		if waiting {
			s.settlers.Add(-1)
		}
	}()
	for {
		v, found, err := get()
		if err != nil || found {
			return v, found, err
		}
		if !time.Now().Before(deadline) {
			return zero, false, nil
		}
		if !waiting {
			if s.settlers.Add(1) > MaxSettlers {
				s.settlers.Add(-1)
				return zero, false, nil
			}
			waiting = true
		}
		select {
		case <-ctx.Done():
			return zero, false, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func isPersonalOwnerAllowed(p ext.Principal) bool {
	if p.ID == "" || p.ID == "anonymous" || p.ID == "local" || strings.HasPrefix(p.ID, "token:") {
		return false
	}
	return !slices.ContainsFunc(p.Roles, func(r string) bool { return strings.HasPrefix(r, "scope:") })
}

func personalRoles(roles []string) []string {
	var out []string
	for _, r := range roles {
		if r == "" || r == "admin" || strings.HasPrefix(r, "scope:") || strings.HasPrefix(r, ext.BaseRolePrefix) || strings.HasPrefix(r, ext.TeamRolePrefix) {
			continue
		}
		if !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	return out
}

func ownerMatches(a, b string) bool {
	if a == b {
		return true
	}
	return strings.HasPrefix(a, domain.UserIDPrefix) && strings.HasPrefix(b, domain.UserIDPrefix) && strings.EqualFold(a, b)
}
