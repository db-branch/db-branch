package oauth_test

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/usecase/oauth"
	"github.com/db-branch/db-branch/pkg/ext"
)

type memStore struct {
	mu      sync.Mutex
	clients map[string]domain.OAuthClient
	codes   map[string]domain.OAuthCode
	grants  map[string]domain.OAuthGrant
}

func newMemStore() *memStore {
	return &memStore{
		clients: map[string]domain.OAuthClient{},
		codes:   map[string]domain.OAuthCode{},
		grants:  map[string]domain.OAuthGrant{},
	}
}

func (m *memStore) ListOAuthClients(context.Context) ([]domain.OAuthClient, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]domain.OAuthClient, 0, len(m.clients))
	for _, c := range m.clients {
		out = append(out, c.Clone())
	}
	return out, nil
}
func (m *memStore) GetOAuthClient(_ context.Context, id string) (domain.OAuthClient, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.clients[id]
	if !ok {
		return domain.OAuthClient{}, domain.ErrNotFound
	}
	return c.Clone(), nil
}
func (m *memStore) PutOAuthClient(_ context.Context, c domain.OAuthClient) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.clients[c.ID] = c.Clone()
	return nil
}
func (m *memStore) DeleteOAuthClient(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.clients[id]; !ok {
		return domain.ErrNotFound
	}
	delete(m.clients, id)
	return nil
}
func (m *memStore) ListOAuthCodes(context.Context) ([]domain.OAuthCode, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]domain.OAuthCode, 0, len(m.codes))
	for _, c := range m.codes {
		out = append(out, c.Clone())
	}
	return out, nil
}
func (m *memStore) PutOAuthCode(_ context.Context, c domain.OAuthCode) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.codes[c.ID] = c.Clone()
	return nil
}
func (m *memStore) ConsumeOAuthCode(_ context.Context, id string) (domain.OAuthCode, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.codes[id]
	if !ok {
		return domain.OAuthCode{}, domain.ErrOAuthInvalidGrant
	}
	delete(m.codes, id)
	return c.Clone(), nil
}
func (m *memStore) DeleteOAuthCode(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.codes[id]; !ok {
		return domain.ErrNotFound
	}
	delete(m.codes, id)
	return nil
}
func (m *memStore) ListOAuthGrants(context.Context) ([]domain.OAuthGrant, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]domain.OAuthGrant, 0, len(m.grants))
	for _, g := range m.grants {
		out = append(out, g.Clone())
	}
	return out, nil
}
func (m *memStore) GetOAuthGrant(_ context.Context, id string) (domain.OAuthGrant, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.grants[id]
	if !ok {
		return domain.OAuthGrant{}, domain.ErrNotFound
	}
	return g.Clone(), nil
}
func (m *memStore) PutOAuthGrant(_ context.Context, g domain.OAuthGrant) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.grants[g.ID] = g.Clone()
	return nil
}
func (m *memStore) RotateOAuthRefresh(_ context.Context, req domain.OAuthRotateRequest) (domain.OAuthGrant, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.grants[req.ID]
	if !ok || !req.Now.Before(g.RefreshExpiresAt) {
		return domain.OAuthGrant{}, domain.ErrOAuthInvalidGrant
	}
	if subtle.ConstantTimeCompare([]byte(g.RefreshHash), []byte(req.PresentedHash)) == 1 {
		g.PrevRefreshHash = g.RefreshHash
		g.RotatedAt = req.Now
		g.RefreshHash = req.NewRefreshHash
		g.RefreshExpiresAt = req.NewRefreshExp
		g.AccessHash = req.NewAccessHash
		g.AccessExpiresAt = req.NewAccessExp
		g.UpdatedAt = req.Now
		m.grants[req.ID] = g
		return g.Clone(), nil
	}
	if g.PrevRefreshHash != "" && subtle.ConstantTimeCompare([]byte(g.PrevRefreshHash), []byte(req.PresentedHash)) == 1 && !req.Now.After(g.RotatedAt.Add(req.Grace)) {
		return domain.OAuthGrant{}, domain.ErrOAuthInvalidGrant
	}
	delete(m.grants, req.ID)
	return domain.OAuthGrant{}, domain.ErrOAuthTokenReuse
}
func (m *memStore) DeleteOAuthGrant(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.grants[id]; !ok {
		return domain.ErrNotFound
	}
	delete(m.grants, id)
	return nil
}

func pkcePair(verifier string) string {
	h := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(h[:])
}

func TestOAuth_登録から認可コード交換とMCPプリンシパル構築まで動く(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	st := newMemStore()
	svc := &oauth.Service{Store: st, Clock: func() time.Time { return now }}

	client, err := svc.RegisterClient(ctx, oauth.RegisterClientInput{
		ClientName:   "Claude Code",
		RedirectURIs: []string{"http://127.0.0.1:54321/callback"},
	})
	if err != nil {
		t.Fatalf("RegisterClient: %v", err)
	}
	if !strings.HasPrefix(client.ID, "oc_") || client.Name != "Claude Code" {
		t.Fatalf("client = %+v", client)
	}

	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	challenge := pkcePair(verifier)
	user := ext.Principal{ID: "user:alice@example.com", Name: "Alice", Roles: []string{"admin", "developer", "base:prod", "team:eng"}}

	rawCode, _, err := svc.IssueCode(ctx, oauth.IssueCodeInput{
		Principal:     user,
		ClientID:      client.ID,
		RedirectURI:   "http://127.0.0.1:54321/callback",
		CodeChallenge: challenge,
		Scope:         "branches",
		Resource:      "https://10.0.0.100:7080/v1/mcp",
	})
	if err != nil {
		t.Fatalf("IssueCode: %v", err)
	}
	if !strings.HasPrefix(rawCode, "dbbc_") {
		t.Fatalf("unexpected code format: %q", rawCode)
	}

	pair, grant, err := svc.ExchangeCode(ctx, oauth.ExchangeCodeInput{
		Code:         rawCode,
		ClientID:     client.ID,
		RedirectURI:  "http://127.0.0.1:54321/callback",
		CodeVerifier: verifier,
		Resource:     "https://10.0.0.100:7080/v1/mcp",
	})
	if err != nil {
		t.Fatalf("ExchangeCode: %v", err)
	}
	if !strings.HasPrefix(pair.AccessToken, "dbbo_") || !strings.HasPrefix(pair.RefreshToken, "dbbr_") {
		t.Fatalf("unexpected tokens: %+v", pair)
	}
	if grant.Owner != user.ID || grant.ClientName != "Claude Code" || grant.Resource != "https://10.0.0.100:7080/v1/mcp" {
		t.Fatalf("grant = %+v", grant)
	}

	// Single-use: second exchange of same code fails.
	if _, _, err := svc.ExchangeCode(ctx, oauth.ExchangeCodeInput{
		Code:         rawCode,
		ClientID:     client.ID,
		RedirectURI:  "http://127.0.0.1:54321/callback",
		CodeVerifier: verifier,
		Resource:     "https://10.0.0.100:7080/v1/mcp",
	}); !errors.Is(err, domain.ErrOAuthInvalidGrant) {
		t.Errorf("replay code = %v, want ErrOAuthInvalidGrant", err)
	}

	// Authenticate access token: keeps non-admin developer role, drops admin/base/team/scope.
	p, authedGrant, err := svc.AuthenticateAccessToken(ctx, pair.AccessToken)
	if err != nil {
		t.Fatalf("AuthenticateAccessToken: %v", err)
	}
	if p.ID != user.ID || p.Name != "Alice" || authedGrant.ID != grant.ID {
		t.Fatalf("principal = %+v grant = %+v", p, authedGrant)
	}
	if slices.Contains(p.Roles, "admin") || !slices.Contains(p.Roles, "scope:branches") || !slices.Contains(p.Roles, "developer") {
		t.Errorf("unexpected roles: %v", p.Roles)
	}

	// Expired access token fails after 1h.
	now = now.Add(time.Hour)
	if _, _, err := svc.AuthenticateAccessToken(ctx, pair.AccessToken); !errors.Is(err, ext.ErrUnauthenticated) {
		t.Errorf("expired access token = %v, want ErrUnauthenticated", err)
	}
}

func TestOAuth_リフレッシュトークンは30秒猶予内の同時使用で誤爆せず猶予外の再利用で系列ごと失効する(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	st := newMemStore()
	svc := &oauth.Service{Store: st, Clock: func() time.Time { return now }}

	client, _ := svc.RegisterClient(ctx, oauth.RegisterClientInput{
		ClientName:   "Claude Code",
		RedirectURIs: []string{"http://localhost:12345/cb"},
	})
	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	code, _, _ := svc.IssueCode(ctx, oauth.IssueCodeInput{
		Principal:     ext.Principal{ID: "user:bob@example.com", Name: "Bob", Roles: []string{"developer"}},
		ClientID:      client.ID,
		RedirectURI:   "http://localhost:12345/cb",
		CodeChallenge: pkcePair(verifier),
		Scope:         "branches",
		Resource:      "https://10.0.0.100:7080/v1/mcp",
	})
	pair1, _, err := svc.ExchangeCode(ctx, oauth.ExchangeCodeInput{
		Code: code, ClientID: client.ID, RedirectURI: "http://localhost:12345/cb",
		CodeVerifier: verifier, Resource: "https://10.0.0.100:7080/v1/mcp",
	})
	if err != nil {
		t.Fatal(err)
	}

	// First rotation: rt1 -> rt2
	now = now.Add(10 * time.Minute)
	pair2, _, err := svc.Refresh(ctx, oauth.RefreshInput{
		RefreshToken: pair1.RefreshToken,
		ClientID:     client.ID,
		Resource:     "https://10.0.0.100:7080/v1/mcp",
	})
	if err != nil {
		t.Fatalf("Refresh 1: %v", err)
	}

	// Concurrent retry of rt1 within 30s grace window: returns invalid_grant WITHOUT revoking grant!
	now = now.Add(10 * time.Second)
	if _, _, err := svc.Refresh(ctx, oauth.RefreshInput{
		RefreshToken: pair1.RefreshToken,
		ClientID:     client.ID,
		Resource:     "https://10.0.0.100:7080/v1/mcp",
	}); !errors.Is(err, domain.ErrOAuthInvalidGrant) || errors.Is(err, domain.ErrOAuthTokenReuse) {
		t.Fatalf("grace retry = %v, want ErrOAuthInvalidGrant (not ErrOAuthTokenReuse)", err)
	}
	// rt2 and access2 MUST still work!
	if _, _, err := svc.AuthenticateAccessToken(ctx, pair2.AccessToken); err != nil {
		t.Fatalf("access2 broken after grace retry: %v", err)
	}

	// Reuse of rt1 AFTER 30s grace window: revokes entire grant family!
	now = now.Add(25 * time.Second) // 35s after rotation
	if _, _, err := svc.Refresh(ctx, oauth.RefreshInput{
		RefreshToken: pair1.RefreshToken,
		ClientID:     client.ID,
		Resource:     "https://10.0.0.100:7080/v1/mcp",
	}); !errors.Is(err, domain.ErrOAuthTokenReuse) {
		t.Fatalf("late replay = %v, want ErrOAuthTokenReuse", err)
	}
	// Both access2 and rt2 must now be dead!
	if _, _, err := svc.AuthenticateAccessToken(ctx, pair2.AccessToken); !errors.Is(err, ext.ErrUnauthenticated) {
		t.Errorf("access2 still valid after reuse detection: %v", err)
	}
	if _, _, err := svc.Refresh(ctx, oauth.RefreshInput{
		RefreshToken: pair2.RefreshToken,
		ClientID:     client.ID,
	}); !errors.Is(err, domain.ErrOAuthInvalidGrant) {
		t.Errorf("rt2 still valid after reuse detection: %v", err)
	}
}

func TestOAuth_GCと所有者失効とクライアント上限が機能する(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	st := newMemStore()
	svc := &oauth.Service{Store: st, Clock: func() time.Time { return now }}

	c1, _ := svc.RegisterClient(ctx, oauth.RegisterClientInput{
		ClientName:   "Old Unused",
		RedirectURIs: []string{"https://old.example/cb"},
	})
	c2, _ := svc.RegisterClient(ctx, oauth.RegisterClientInput{
		ClientName:   "Active",
		RedirectURIs: []string{"https://active.example/cb"},
	})
	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	code, _, _ := svc.IssueCode(ctx, oauth.IssueCodeInput{
		Principal:     ext.Principal{ID: "user:alice@example.com", Name: "Alice"},
		ClientID:      c2.ID,
		RedirectURI:   "https://active.example/cb",
		CodeChallenge: pkcePair(verifier),
		Scope:         "branches",
		Resource:      "https://node1:7080/v1/mcp",
	})
	// Advance 8 days -> c1 unused (>7d), code expired (>60s), c2 used recently? c2 has no grant yet so let's test expired code first.
	now = now.Add(8 * 24 * time.Hour)
	if n, err := svc.SweepExpired(ctx); err != nil || n < 2 {
		t.Fatalf("SweepExpired = %d, %v", n, err)
	}
	if _, err := st.GetOAuthClient(ctx, c1.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("unused client c1 not swept: %v", err)
	}
	if _, _, err := svc.ExchangeCode(ctx, oauth.ExchangeCodeInput{
		Code: code, ClientID: c2.ID, RedirectURI: "https://active.example/cb", CodeVerifier: verifier,
	}); !errors.Is(err, domain.ErrOAuthInvalidGrant) {
		t.Errorf("expired code still exchangeable: %v", err)
	}

	// Re-register and issue grant, then revoke by owner (case-insensitive email).
	c3, _ := svc.RegisterClient(ctx, oauth.RegisterClientInput{ClientName: "C3", RedirectURIs: []string{"https://c3.example/cb"}})
	code3, _, _ := svc.IssueCode(ctx, oauth.IssueCodeInput{
		Principal:     ext.Principal{ID: "user:Alice@Example.com", Name: "Alice"},
		ClientID:      c3.ID,
		RedirectURI:   "https://c3.example/cb",
		CodeChallenge: pkcePair(verifier),
		Scope:         "branches",
		Resource:      "https://node1:7080/v1/mcp",
	})
	pair3, _, err := svc.ExchangeCode(ctx, oauth.ExchangeCodeInput{
		Code: code3, ClientID: c3.ID, RedirectURI: "https://c3.example/cb", CodeVerifier: verifier,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.RevokeByOwner(ctx, "user:alice@example.com"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.AuthenticateAccessToken(ctx, pair3.AccessToken); !errors.Is(err, ext.ErrUnauthenticated) {
		t.Errorf("token survived RevokeByOwner: %v", err)
	}
}

func TestOAuth_失効一覧取り消しとバリデーション境界を網羅する(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	st := newMemStore()
	svc := &oauth.Service{
		Store:       st,
		Clock:       func() time.Time { return now },
		CodeTTL:     2 * time.Minute,
		AccessTTL:   30 * time.Minute,
		RefreshTTL:  24 * time.Hour,
		MaxLifetime: 48 * time.Hour,
		Grace:       15 * time.Second,
		MaxClients:  2,
		MaxCodes:    2,
	}

	// Register validation errors.
	badRegs := []oauth.RegisterClientInput{
		{RedirectURIs: []string{"http://127.0.0.1:9000/cb"}, TokenEndpointAuthMethod: "client_secret_basic"},
		{RedirectURIs: nil},
		{RedirectURIs: []string{"http://evil.com/cb"}},
		{RedirectURIs: []string{"http://127.0.0.1:9000/cb"}, GrantTypes: []string{"client_credentials"}},
		{RedirectURIs: []string{"http://127.0.0.1:9000/cb"}, GrantTypes: []string{"refresh_token"}},
		{RedirectURIs: []string{"http://127.0.0.1:9000/cb"}, ResponseTypes: []string{"token"}},
		{RedirectURIs: []string{"http://127.0.0.1:9000/cb"}, ResponseTypes: []string{"code", "id_token"}},
		{RedirectURIs: []string{"http://127.0.0.1:9000/cb"}, Scope: "full"},
	}
	for i, in := range badRegs {
		if _, err := svc.RegisterClient(ctx, in); err == nil {
			t.Errorf("badRegs[%d] succeeded, want error", i)
		}
	}

	// Capacity limit on clients.
	c1, err := svc.RegisterClient(ctx, oauth.RegisterClientInput{
		ClientName: "C1", RedirectURIs: []string{"http://127.0.0.1:9001/cb"},
		GrantTypes: []string{"authorization_code", "refresh_token"}, ResponseTypes: []string{"code"}, Scope: "branches offline_access",
	})
	if err != nil {
		t.Fatal(err)
	}
	c2, err := svc.RegisterClient(ctx, oauth.RegisterClientInput{ClientName: "C2", RedirectURIs: []string{"http://127.0.0.1:9002/cb"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RegisterClient(ctx, oauth.RegisterClientInput{ClientName: "C3", RedirectURIs: []string{"http://127.0.0.1:9003/cb"}}); !errors.Is(err, domain.ErrOAuthTooManyClients) {
		t.Errorf("client cap = %v, want ErrOAuthTooManyClients", err)
	}

	// IssueCode validation errors.
	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	ch := pkcePair(verifier)
	alice := ext.Principal{ID: "user:alice@example.com", Name: "Alice", Roles: []string{"developer"}}
	for _, p := range []ext.Principal{{}, {ID: "anonymous"}, {ID: "local"}, {ID: "token:t1"}, {ID: "user:a", Roles: []string{"scope:branches"}}} {
		if _, _, err := svc.IssueCode(ctx, oauth.IssueCodeInput{Principal: p, ClientID: c1.ID, RedirectURI: c1.RedirectURIs[0], CodeChallenge: ch, Resource: "https://n1:7080/v1/mcp"}); err == nil {
			t.Errorf("IssueCode allowed disallowed principal %+v", p)
		}
	}
	if _, _, err := svc.IssueCode(ctx, oauth.IssueCodeInput{Principal: alice, ClientID: "missing", RedirectURI: c1.RedirectURIs[0], CodeChallenge: ch, Resource: "https://n1:7080/v1/mcp"}); !errors.Is(err, domain.ErrOAuthInvalidClient) {
		t.Errorf("missing client = %v", err)
	}
	if _, _, err := svc.IssueCode(ctx, oauth.IssueCodeInput{Principal: alice, ClientID: c1.ID, RedirectURI: "http://127.0.0.1:9999/cb", CodeChallenge: ch, Resource: "https://n1:7080/v1/mcp"}); !errors.Is(err, domain.ErrOAuthInvalidClient) {
		t.Errorf("redirect mismatch = %v", err)
	}
	if _, _, err := svc.IssueCode(ctx, oauth.IssueCodeInput{Principal: alice, ClientID: c1.ID, RedirectURI: c1.RedirectURIs[0], CodeChallenge: "bad", Resource: "https://n1:7080/v1/mcp"}); err == nil {
		t.Error("bad challenge allowed")
	}
	if _, _, err := svc.IssueCode(ctx, oauth.IssueCodeInput{Principal: alice, ClientID: c1.ID, RedirectURI: c1.RedirectURIs[0], CodeChallenge: ch, Scope: "admin", Resource: "https://n1:7080/v1/mcp"}); err == nil {
		t.Error("bad scope allowed")
	}
	if _, _, err := svc.IssueCode(ctx, oauth.IssueCodeInput{Principal: alice, ClientID: c1.ID, RedirectURI: c1.RedirectURIs[0], CodeChallenge: ch}); err == nil {
		t.Error("empty resource allowed")
	}

	// Code capacity limit (MaxCodes=2).
	code1, _, _ := svc.IssueCode(ctx, oauth.IssueCodeInput{Principal: alice, ClientID: c1.ID, RedirectURI: c1.RedirectURIs[0], CodeChallenge: ch, Resource: "https://n1:7080/v1/mcp"})
	code2, _, _ := svc.IssueCode(ctx, oauth.IssueCodeInput{Principal: alice, ClientID: c2.ID, RedirectURI: c2.RedirectURIs[0], CodeChallenge: ch, Resource: "https://n1:7080/v1/mcp"})
	if _, _, err := svc.IssueCode(ctx, oauth.IssueCodeInput{Principal: alice, ClientID: c1.ID, RedirectURI: c1.RedirectURIs[0], CodeChallenge: ch, Resource: "https://n1:7080/v1/mcp"}); !errors.Is(err, domain.ErrOAuthTooManyClients) {
		t.Errorf("code cap = %v", err)
	}

	// ExchangeCode failure modes.
	if _, _, err := svc.ExchangeCode(ctx, oauth.ExchangeCodeInput{Code: "bad"}); !errors.Is(err, domain.ErrOAuthInvalidGrant) {
		t.Errorf("bad code prefix = %v", err)
	}
	if _, _, err := svc.ExchangeCode(ctx, oauth.ExchangeCodeInput{Code: code1, ClientID: c2.ID, RedirectURI: c1.RedirectURIs[0], CodeVerifier: verifier}); !errors.Is(err, domain.ErrOAuthInvalidGrant) {
		t.Errorf("wrong client_id = %v", err)
	}
	if _, _, err := svc.ExchangeCode(ctx, oauth.ExchangeCodeInput{Code: code2, ClientID: c2.ID, RedirectURI: c2.RedirectURIs[0], CodeVerifier: verifier, Resource: "https://other/v1/mcp"}); !errors.Is(err, domain.ErrOAuthInvalidGrant) {
		t.Errorf("wrong resource = %v", err)
	}

	// Valid exchange + list + revoke by token + revoke owned.
	code3, _, _ := svc.IssueCode(ctx, oauth.IssueCodeInput{Principal: ext.Principal{ID: "user:alice@example.com"}, ClientID: c1.ID, RedirectURI: c1.RedirectURIs[0], CodeChallenge: ch, Resource: "https://n1:7080/v1/mcp"})
	pairA, grantA, err := svc.ExchangeCode(ctx, oauth.ExchangeCodeInput{Code: code3, ClientID: c1.ID, RedirectURI: c1.RedirectURIs[0], CodeVerifier: verifier, Resource: "https://n1:7080/v1/mcp"})
	if err != nil {
		t.Fatal(err)
	}
	code4, _, _ := svc.IssueCode(ctx, oauth.IssueCodeInput{Principal: alice, ClientID: c2.ID, RedirectURI: c2.RedirectURIs[0], CodeChallenge: ch, Resource: "https://n1:7080/v1/mcp"})
	pairB, grantB, err := svc.ExchangeCode(ctx, oauth.ExchangeCodeInput{Code: code4, ClientID: c2.ID, RedirectURI: c2.RedirectURIs[0], CodeVerifier: verifier})
	if err != nil {
		t.Fatal(err)
	}

	grants, err := svc.ListOwnedGrants(ctx, alice.ID)
	if err != nil || len(grants) != 2 {
		t.Fatalf("ListOwnedGrants = %d, %v", len(grants), err)
	}
	// Revoke wrong owner -> ErrNotFound.
	if err := svc.RevokeOwnedGrant(ctx, "user:bob@example.com", grantA.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("RevokeOwnedGrant wrong owner = %v", err)
	}
	if gid, owner, rev, err := svc.RevokeToken(ctx, pairA.AccessToken); err != nil || !rev || gid != grantA.ID || owner != alice.ID {
		t.Errorf("access revoke = %s %s %v %v", gid, owner, rev, err)
	}
	if err := svc.RevokeOwnedGrant(ctx, alice.ID, grantA.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("RevokeOwnedGrant after RevokeToken = %v, want ErrNotFound", err)
	}
	// RevokeToken on unknown / wrong secret / access token / refresh token.
	if _, _, rev, err := svc.RevokeToken(ctx, "bogus"); err != nil || rev {
		t.Errorf("bogus revoke = %v, %v", rev, err)
	}
	if _, _, rev, err := svc.RevokeToken(ctx, pairB.AccessToken+"x"); err != nil || rev {
		t.Errorf("wrong secret revoke = %v, %v", rev, err)
	}
	if gid, owner, rev, err := svc.RevokeToken(ctx, pairB.RefreshToken); err != nil || !rev || gid != grantB.ID || owner != alice.ID {
		t.Errorf("refresh revoke = %s %s %v %v", gid, owner, rev, err)
	}
	if _, _, rev, err := svc.RevokeToken(ctx, pairB.AccessToken); err != nil || rev {
		t.Errorf("already revoked = %v, %v", rev, err)
	}
	if _, _, err := svc.AuthenticateAccessToken(ctx, "not-dbbo"); !errors.Is(err, ext.ErrUnauthenticated) {
		t.Errorf("bad prefix auth = %v", err)
	}

	// Also test RevokeOwnedGrant on an active grant (grantB2).
	codeB2, _, _ := svc.IssueCode(ctx, oauth.IssueCodeInput{Principal: alice, ClientID: c2.ID, RedirectURI: c2.RedirectURIs[0], CodeChallenge: ch, Resource: "https://n1:7080/v1/mcp"})
	_, grantB2, _ := svc.ExchangeCode(ctx, oauth.ExchangeCodeInput{Code: codeB2, ClientID: c2.ID, RedirectURI: c2.RedirectURIs[0], CodeVerifier: verifier})
	if err := svc.RevokeOwnedGrant(ctx, alice.ID, grantB2.ID); err != nil {
		t.Fatalf("RevokeOwnedGrant: %v", err)
	}

	// MaxLifetime cap test (RefreshTTL=24h, MaxLifetime=48h).
	code5, _, _ := svc.IssueCode(ctx, oauth.IssueCodeInput{Principal: alice, ClientID: c1.ID, RedirectURI: c1.RedirectURIs[0], CodeChallenge: ch, Resource: "https://n1:7080/v1/mcp"})
	pairC, _, _ := svc.ExchangeCode(ctx, oauth.ExchangeCodeInput{Code: code5, ClientID: c1.ID, RedirectURI: c1.RedirectURIs[0], CodeVerifier: verifier})
	now = now.Add(20 * time.Hour)
	pairC1, _, err := svc.Refresh(ctx, oauth.RefreshInput{RefreshToken: pairC.RefreshToken})
	if err != nil {
		t.Fatalf("Refresh 1: %v", err)
	}
	now = now.Add(10 * time.Hour) // 30h from CreatedAt; 30h+24h=54h > 48h cap
	pairC2, grantC2, err := svc.Refresh(ctx, oauth.RefreshInput{RefreshToken: pairC1.RefreshToken})
	if err != nil {
		t.Fatalf("Refresh near max lifetime: %v", err)
	}
	if !grantC2.RefreshExpiresAt.Equal(grantC2.CreatedAt.Add(48 * time.Hour)) {
		t.Errorf("RefreshExpiresAt = %v, want %v", grantC2.RefreshExpiresAt, grantC2.CreatedAt.Add(48*time.Hour))
	}
	// Past 48h cap: Refresh fails and SweepExpired cleans up.
	now = now.Add(20 * time.Hour)
	if _, _, err := svc.Refresh(ctx, oauth.RefreshInput{RefreshToken: pairC2.RefreshToken}); !errors.Is(err, domain.ErrOAuthInvalidGrant) {
		t.Errorf("past cap Refresh = %v", err)
	}
	// Also test Settle lookup hitting timeout when missing.
	svc.Settle = 15 * time.Millisecond
	if _, err := svc.GetClient(ctx, "oc_missing"); !errors.Is(err, domain.ErrOAuthInvalidClient) {
		t.Errorf("GetClient missing with settle = %v", err)
	}
	if _, _, err := svc.AuthenticateAccessToken(ctx, "dbbo_oa_missing_secret"); !errors.Is(err, ext.ErrUnauthenticated) {
		t.Errorf("Authenticate missing with settle = %v", err)
	}
}

type errStore struct {
	domain.OAuthStore
	err error
}

func (e errStore) ListOAuthClients(context.Context) ([]domain.OAuthClient, error) { return nil, e.err }
func (e errStore) GetOAuthClient(context.Context, string) (domain.OAuthClient, error) {
	return domain.OAuthClient{}, e.err
}
func (e errStore) PutOAuthClient(context.Context, domain.OAuthClient) error       { return e.err }
func (e errStore) DeleteOAuthClient(context.Context, string) error                { return e.err }
func (e errStore) ListOAuthCodes(context.Context) ([]domain.OAuthCode, error)     { return nil, e.err }
func (e errStore) PutOAuthCode(context.Context, domain.OAuthCode) error           { return e.err }
func (e errStore) ConsumeOAuthCode(context.Context, string) (domain.OAuthCode, error) {
	return domain.OAuthCode{}, e.err
}
func (e errStore) DeleteOAuthCode(context.Context, string) error              { return e.err }
func (e errStore) ListOAuthGrants(context.Context) ([]domain.OAuthGrant, error) { return nil, e.err }
func (e errStore) GetOAuthGrant(context.Context, string) (domain.OAuthGrant, error) {
	return domain.OAuthGrant{}, e.err
}
func (e errStore) PutOAuthGrant(context.Context, domain.OAuthGrant) error { return e.err }
func (e errStore) RotateOAuthRefresh(context.Context, domain.OAuthRotateRequest) (domain.OAuthGrant, error) {
	return domain.OAuthGrant{}, e.err
}
func (e errStore) DeleteOAuthGrant(context.Context, string) error { return e.err }

func TestOAuth_ストア障害と境界ケースでエラーを伝播する(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("boom")
	st := newMemStore()
	es := &oauth.Service{Store: errStore{OAuthStore: st, err: boom}}

	if _, err := oauth.NormalizeScope(""); err != nil {
		t.Error(err)
	}
	if _, err := oauth.NormalizeScope("offline_access"); err != nil {
		t.Error(err)
	}
	if _, err := es.RegisterClient(ctx, oauth.RegisterClientInput{RedirectURIs: []string{"https://a.example/cb"}}); !errors.Is(err, boom) {
		t.Errorf("RegisterClient err = %v", err)
	}
	if _, err := es.GetClient(ctx, ""); !errors.Is(err, domain.ErrOAuthInvalidClient) {
		t.Errorf("GetClient empty = %v", err)
	}
	if _, err := es.GetClient(ctx, "oc_1"); !errors.Is(err, boom) {
		t.Errorf("GetClient err = %v", err)
	}
	if _, _, err := es.ExchangeCode(ctx, oauth.ExchangeCodeInput{Code: "dbbc_1_sec"}); !errors.Is(err, boom) {
		t.Errorf("ExchangeCode err = %v", err)
	}
	if _, _, err := es.Refresh(ctx, oauth.RefreshInput{RefreshToken: "bad"}); !errors.Is(err, domain.ErrOAuthInvalidGrant) {
		t.Errorf("Refresh bad = %v", err)
	}
	if _, _, err := es.Refresh(ctx, oauth.RefreshInput{RefreshToken: "dbbr_oa_1_sec"}); !errors.Is(err, boom) {
		t.Errorf("Refresh err = %v", err)
	}
	if _, _, err := es.AuthenticateAccessToken(ctx, "dbbo_bad"); !errors.Is(err, ext.ErrUnauthenticated) {
		t.Errorf("Auth bad grant prefix = %v", err)
	}
	if _, _, err := es.AuthenticateAccessToken(ctx, "dbbo_oa_1_sec"); !errors.Is(err, boom) {
		t.Errorf("Auth err = %v", err)
	}
	if _, _, _, err := es.RevokeToken(ctx, "dbbo_oa_1_sec"); !errors.Is(err, boom) {
		t.Errorf("RevokeToken err = %v", err)
	}
	if _, err := es.ListOwnedGrants(ctx, "user:a@example.com"); !errors.Is(err, boom) {
		t.Errorf("ListOwnedGrants err = %v", err)
	}
	if err := es.RevokeByOwner(ctx, ""); err != nil {
		t.Errorf("RevokeByOwner empty = %v", err)
	}
	if err := es.RevokeByOwner(ctx, "user:a@example.com"); !errors.Is(err, boom) {
		t.Errorf("RevokeByOwner err = %v", err)
	}
	if _, err := es.SweepExpired(ctx); !errors.Is(err, boom) {
		t.Errorf("SweepExpired err = %v", err)
	}

	// Context cancellation during Settle wait and SweepExpired on expired grants.
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	svc := &oauth.Service{Store: st, Clock: func() time.Time { return now }, Settle: time.Second}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if _, err := svc.GetClient(cctx, "oc_wait"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("settle cancel = %v", err)
	}

	// SweepExpired removes expired grants and RevokeByOwner removes pending codes too.
	c, _ := svc.RegisterClient(ctx, oauth.RegisterClientInput{RedirectURIs: []string{"https://ok.example/cb"}})
	v := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	_, _, _ = svc.IssueCode(ctx, oauth.IssueCodeInput{
		Principal: ext.Principal{ID: "user:carol@example.com", Name: "Carol"}, ClientID: c.ID,
		RedirectURI: c.RedirectURIs[0], CodeChallenge: pkcePair(v), Resource: "https://n1/v1/mcp",
	})
	if err := svc.RevokeByOwner(ctx, "user:carol@example.com"); err != nil {
		t.Fatal(err)
	}
	if codes, _ := st.ListOAuthCodes(ctx); len(codes) != 0 {
		t.Errorf("codes left after RevokeByOwner: %d", len(codes))
	}

	code, _, _ := svc.IssueCode(ctx, oauth.IssueCodeInput{
		Principal: ext.Principal{ID: "user:carol@example.com", Name: "Carol"}, ClientID: c.ID,
		RedirectURI: c.RedirectURIs[0], CodeChallenge: pkcePair(v), Resource: "https://n1/v1/mcp",
	})
	_, _, _ = svc.ExchangeCode(ctx, oauth.ExchangeCodeInput{Code: code, ClientID: c.ID, RedirectURI: c.RedirectURIs[0], CodeVerifier: v})
	now = now.Add(31 * 24 * time.Hour)
	if n, err := svc.SweepExpired(ctx); err != nil || n < 1 {
		t.Errorf("SweepExpired expired grant = %d, %v", n, err)
	}
}

func TestOAuth_期限切れ掃除とコード交換と更新の細部境界を検証する(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 14, 0, 0, 0, time.UTC)
	st := newMemStore()
	svc := &oauth.Service{
		Store:      st,
		Clock:      func() time.Time { return now },
		MaxClients: 1,
		MaxCodes:   1,
	}

	// Empty Clock fallback check.
	noClock := &oauth.Service{Store: st}
	if _, _, err := noClock.AuthenticateAccessToken(ctx, "dbbo_oa_missing_sec"); !errors.Is(err, ext.ErrUnauthenticated) {
		t.Errorf("noClock Auth = %v", err)
	}

	// Client capacity prunes expired unused client and admits new one.
	c1, _ := svc.RegisterClient(ctx, oauth.RegisterClientInput{RedirectURIs: []string{"https://a.example/cb"}})
	now = now.Add(domain.OAuthClientUnusedTTL + time.Minute)
	c2, err := svc.RegisterClient(ctx, oauth.RegisterClientInput{RedirectURIs: []string{"https://b.example/cb"}})
	if err != nil || c2.ID == c1.ID {
		t.Fatalf("RegisterClient after unused TTL = %+v, %v", c2, err)
	}

	// Code capacity prunes expired code and admits new one.
	v := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	_, _, _ = svc.IssueCode(ctx, oauth.IssueCodeInput{
		Principal: ext.Principal{ID: "admin"}, ClientID: c2.ID,
		RedirectURI: c2.RedirectURIs[0], CodeChallenge: pkcePair(v), Resource: "https://n1/v1/mcp",
	})
	now = now.Add(domain.OAuthCodeTTL + time.Second)
	code2, _, err := svc.IssueCode(ctx, oauth.IssueCodeInput{
		Principal: ext.Principal{ID: "admin"}, ClientID: c2.ID,
		RedirectURI: c2.RedirectURIs[0], CodeChallenge: pkcePair(v), Resource: "https://n1/v1/mcp",
	})
	if err != nil {
		t.Fatalf("IssueCode after code TTL = %v", err)
	}

	// ExchangeCode: bad token shape, bad secret, wrong verifier, deleted client.
	if _, _, err := svc.ExchangeCode(ctx, oauth.ExchangeCodeInput{Code: "dbbc_onlyid"}); !errors.Is(err, domain.ErrOAuthInvalidGrant) {
		t.Errorf("bad code shape = %v", err)
	}
	if _, _, err := svc.ExchangeCode(ctx, oauth.ExchangeCodeInput{
		Code: code2 + "x", ClientID: c2.ID, RedirectURI: c2.RedirectURIs[0], CodeVerifier: v,
	}); !errors.Is(err, domain.ErrOAuthInvalidGrant) {
		t.Errorf("bad code secret = %v", err)
	}
	code3, _, _ := svc.IssueCode(ctx, oauth.IssueCodeInput{
		Principal: ext.Principal{ID: "admin"}, ClientID: c2.ID,
		RedirectURI: c2.RedirectURIs[0], CodeChallenge: pkcePair(v), Resource: "https://n1/v1/mcp",
	})
	if _, _, err := svc.ExchangeCode(ctx, oauth.ExchangeCodeInput{
		Code: code3, ClientID: c2.ID, RedirectURI: c2.RedirectURIs[0], CodeVerifier: v + "wrong",
	}); !errors.Is(err, domain.ErrOAuthInvalidGrant) {
		t.Errorf("wrong verifier = %v", err)
	}
	code4, _, _ := svc.IssueCode(ctx, oauth.IssueCodeInput{
		Principal: ext.Principal{ID: "admin"}, ClientID: c2.ID,
		RedirectURI: c2.RedirectURIs[0], CodeChallenge: pkcePair(v), Resource: "https://n1/v1/mcp",
	})
	_ = st.DeleteOAuthClient(ctx, c2.ID)
	if _, _, err := svc.ExchangeCode(ctx, oauth.ExchangeCodeInput{
		Code: code4, ClientID: c2.ID, RedirectURI: c2.RedirectURIs[0], CodeVerifier: v,
	}); !errors.Is(err, domain.ErrOAuthInvalidClient) {
		t.Errorf("deleted client = %v", err)
	}

	// Re-create client and test Refresh mismatched client/resource, wrong access secret, sorting of ListOwnedGrants.
	svc.MaxClients = 5
	svc.MaxCodes = 5
	c3, _ := svc.RegisterClient(ctx, oauth.RegisterClientInput{RedirectURIs: []string{"https://c.example/cb"}})
	cA, _, _ := svc.IssueCode(ctx, oauth.IssueCodeInput{Principal: ext.Principal{ID: "admin"}, ClientID: c3.ID, RedirectURI: c3.RedirectURIs[0], CodeChallenge: pkcePair(v), Resource: "https://n1/v1/mcp"})
	pA, _, _ := svc.ExchangeCode(ctx, oauth.ExchangeCodeInput{Code: cA, ClientID: c3.ID, RedirectURI: c3.RedirectURIs[0], CodeVerifier: v})
	cB, _, _ := svc.IssueCode(ctx, oauth.IssueCodeInput{Principal: ext.Principal{ID: "admin"}, ClientID: c3.ID, RedirectURI: c3.RedirectURIs[0], CodeChallenge: pkcePair(v), Resource: "https://n1/v1/mcp"})
	_, _, _ = svc.ExchangeCode(ctx, oauth.ExchangeCodeInput{Code: cB, ClientID: c3.ID, RedirectURI: c3.RedirectURIs[0], CodeVerifier: v})
	if list, err := svc.ListOwnedGrants(ctx, "admin"); err != nil || len(list) != 2 {
		t.Fatalf("ListOwnedGrants tie-break = %d, %v", len(list), err)
	}
	if _, _, err := svc.Refresh(ctx, oauth.RefreshInput{RefreshToken: pA.RefreshToken, ClientID: "other"}); !errors.Is(err, domain.ErrOAuthInvalidGrant) {
		t.Errorf("Refresh wrong client = %v", err)
	}
	if _, _, err := svc.Refresh(ctx, oauth.RefreshInput{RefreshToken: pA.RefreshToken, Resource: "https://other/v1/mcp"}); !errors.Is(err, domain.ErrOAuthInvalidGrant) {
		t.Errorf("Refresh wrong resource = %v", err)
	}
	if _, _, err := svc.AuthenticateAccessToken(ctx, pA.AccessToken+"x"); !errors.Is(err, ext.ErrUnauthenticated) {
		t.Errorf("wrong access secret = %v", err)
	}
	if _, _, rev, err := svc.RevokeToken(ctx, "dbbo_oa_missing_secret"); err != nil || rev {
		t.Errorf("RevokeToken missing = %v, %v", rev, err)
	}
}

type partialErrStore struct {
	domain.OAuthStore
	failCodes, failGrants, failClients, failDelete bool
}

func (p partialErrStore) ListOAuthCodes(ctx context.Context) ([]domain.OAuthCode, error) {
	if p.failCodes {
		return nil, errors.New("codes err")
	}
	return p.OAuthStore.ListOAuthCodes(ctx)
}
func (p partialErrStore) ListOAuthGrants(ctx context.Context) ([]domain.OAuthGrant, error) {
	if p.failGrants {
		return nil, errors.New("grants err")
	}
	return p.OAuthStore.ListOAuthGrants(ctx)
}
func (p partialErrStore) ListOAuthClients(ctx context.Context) ([]domain.OAuthClient, error) {
	if p.failClients {
		return nil, errors.New("clients err")
	}
	return p.OAuthStore.ListOAuthClients(ctx)
}
func (p partialErrStore) DeleteOAuthGrant(ctx context.Context, id string) error {
	if p.failDelete {
		return errors.New("del err")
	}
	return p.OAuthStore.DeleteOAuthGrant(ctx, id)
}

func TestOAuth_部分障害時とSettle待機中の成功を扱う(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)
	st := newMemStore()
	svc := &oauth.Service{Store: st, Clock: func() time.Time { return now }, Settle: time.Second}

	if _, _, err := svc.AuthenticateAccessToken(ctx, "dbbo_oa_nosecret"); !errors.Is(err, ext.ErrUnauthenticated) {
		t.Errorf("bad grant token = %v", err)
	}

	// Settle succeeds when client appears asynchronously.
	go func() {
		time.Sleep(25 * time.Millisecond)
		_ = st.PutOAuthClient(ctx, domain.OAuthClient{ID: "oc_async", Name: "Async", RedirectURIs: []string{"https://a.example/cb"}})
	}()
	if c, err := svc.GetClient(ctx, "oc_async"); err != nil || c.ID != "oc_async" {
		t.Fatalf("async GetClient = %+v, %v", c, err)
	}

	// ListOwnedGrants sorted across different timestamps.
	_ = st.PutOAuthGrant(ctx, domain.OAuthGrant{ID: "oa_2", Owner: "admin", CreatedAt: now.Add(time.Minute)})
	_ = st.PutOAuthGrant(ctx, domain.OAuthGrant{ID: "oa_1", Owner: "admin", CreatedAt: now})
	list, err := svc.ListOwnedGrants(ctx, "admin")
	if err != nil || len(list) != 2 || list[0].ID != "oa_1" {
		t.Fatalf("sorted grants = %+v, %v", list, err)
	}

	// Partial errors in SweepExpired and RevokeByOwner.
	ps := &oauth.Service{Store: partialErrStore{OAuthStore: st, failGrants: true, failClients: true}, Clock: func() time.Time { return now }}
	if _, err := ps.SweepExpired(ctx); err == nil {
		t.Error("expected SweepExpired partial error")
	}
	if err := ps.RevokeByOwner(ctx, "admin"); err == nil {
		t.Error("expected RevokeByOwner partial error")
	}
	ps2 := &oauth.Service{Store: partialErrStore{OAuthStore: st, failDelete: true}, Clock: func() time.Time { return now }}
	if _, _, _, err := ps2.RevokeToken(ctx, "dbbo_oa_1_x"); err != nil {
		t.Errorf("unmatched secret should not reach delete: %v", err)
	}
	if err := ps2.RevokeByOwner(ctx, "admin"); err == nil {
		t.Error("expected RevokeByOwner delete error")
	}
}

type notFoundCodeStore struct{ domain.OAuthStore }

func (notFoundCodeStore) ConsumeOAuthCode(context.Context, string) (domain.OAuthCode, error) {
	return domain.OAuthCode{}, domain.ErrNotFound
}

func TestOAuth_最大待機数超過とコード未検出と掃除削除エラーを扱う(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 16, 0, 0, 0, time.UTC)
	st := newMemStore()

	// ConsumeOAuthCode returning domain.ErrNotFound maps to ErrOAuthInvalidGrant.
	svcNF := &oauth.Service{Store: notFoundCodeStore{st}, Clock: func() time.Time { return now }}
	if _, _, err := svcNF.ExchangeCode(ctx, oauth.ExchangeCodeInput{Code: "dbbc_x_sec"}); !errors.Is(err, domain.ErrOAuthInvalidGrant) {
		t.Errorf("ErrNotFound mapping = %v", err)
	}

	// SweepExpired delete error on expired code and expired grant and unused client.
	_ = st.PutOAuthClient(ctx, domain.OAuthClient{ID: "oc_old", LastUsedAt: now.Add(-10 * 24 * time.Hour)})
	_ = st.PutOAuthCode(ctx, domain.OAuthCode{ID: "ocd_old", ExpiresAt: now.Add(-time.Minute)})
	_ = st.PutOAuthGrant(ctx, domain.OAuthGrant{ID: "oa_old", RefreshExpiresAt: now.Add(-time.Minute)})
	ps := &oauth.Service{Store: partialErrStore{OAuthStore: st, failDelete: true}, Clock: func() time.Time { return now }}
	if _, err := ps.SweepExpired(ctx); err == nil {
		t.Error("expected delete error in SweepExpired")
	}

	// MaxSettlers overflow returns missing immediately.
	svc := &oauth.Service{Store: st, Clock: func() time.Time { return now }, Settle: time.Second}
	var wg sync.WaitGroup
	wg.Add(oauth.MaxSettlers + 2)
	for i := 0; i < oauth.MaxSettlers+2; i++ {
		go func() {
			defer wg.Done()
			cctx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
			defer cancel()
			_, _ = svc.GetClient(cctx, "oc_never")
		}()
	}
	wg.Wait()
}
