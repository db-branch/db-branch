package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/usecase/oauth"
	"github.com/db-branch/db-branch/pkg/ext"
)

// Tokens is the API token use case the API needs.
type Tokens interface {
	Create(ctx context.Context, name, scope string, ttl time.Duration) (string, domain.APIToken, error)
	CreateService(ctx context.Context, name, scope string, ttl time.Duration, bases []string, team string) (string, domain.APIToken, error)
	// ListService lists the service tokens (not tied to a person).
	ListService(ctx context.Context) ([]domain.APIToken, error)
	Revoke(ctx context.Context, id string) error
	// Personal tokens act as the person who made them.
	CreatePersonal(ctx context.Context, p ext.Principal, name string, ttl time.Duration) (string, domain.APIToken, error)
	ListOwned(ctx context.Context, owner string) ([]domain.APIToken, error)
	RevokeOwned(ctx context.Context, owner, id string) error
	RevokeByOwner(ctx context.Context, owner string) error
}

type tokenJSON struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Scope     string   `json:"scope"`
	Bases     []string `json:"bases,omitempty"`
	Team      string   `json:"team,omitempty"`
	CreatedAt string   `json:"created_at"`
	ExpiresAt *string  `json:"expires_at"`
	// Token is the secret, only in the answer to its creation.
	Token string `json:"token,omitempty"`
}

func tokenView(t domain.APIToken) tokenJSON {
	return tokenJSON{ID: t.ID, Name: t.Name, Scope: t.Scope, Bases: t.Bases, Team: t.Team, CreatedAt: ts(t.CreatedAt), ExpiresAt: optTS(t.ExpiresAt)}
}

func (s *Server) withTokens(w http.ResponseWriter) bool {
	if s.Tokens == nil {
		writeError(w, http.StatusServiceUnavailable, "not_initialized", "tokens are not available on this node")
		return false
	}
	return true
}

func (s *Server) listTokens(w http.ResponseWriter, r *http.Request) {
	if !s.withTokens(w) {
		return
	}
	list, err := s.Tokens.ListService(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	out := make([]tokenJSON, 0, len(list))
	for _, t := range list {
		out = append(out, tokenView(t))
	}
	writeJSON(w, http.StatusOK, items(out))
}

func (s *Server) createToken(w http.ResponseWriter, r *http.Request) {
	if !s.withTokens(w) {
		return
	}
	var in struct {
		Name  string   `json:"name"`
		Scope string   `json:"scope"`
		TTL   string   `json:"ttl"`
		Bases []string `json:"bases"`
		Team  string   `json:"team"`
	}
	if !decode(w, r, &in) {
		return
	}
	ttl, err := parseTTL(in.TTL)
	if err != nil {
		fail(w, err)
		return
	}
	if in.Scope == "" {
		in.Scope = domain.ScopeBranches
	}
	secret, t, err := s.Tokens.CreateService(r.Context(), in.Name, in.Scope, ttl, in.Bases, in.Team)
	if err != nil {
		fail(w, err)
		return
	}
	v := tokenView(t)
	v.Token = secret
	writeJSON(w, http.StatusCreated, v)
}

func (s *Server) revokeToken(w http.ResponseWriter, r *http.Request) {
	if !s.withTokens(w) {
		return
	}
	id := r.PathValue("id")
	if err := s.Tokens.Revoke(r.Context(), id); err != nil {
		fail(w, err)
		return
	}
	s.revokeTunnels(r.Context(), "auth:token:"+id, "token_revoked")
	w.WriteHeader(http.StatusNoContent)
}

// queryBranch runs one statement on a ready branch as its own user.
func (s *Server) queryBranch(w http.ResponseWriter, r *http.Request, svc Branches, n domain.Name) {
	var in struct {
		SQL         string `json:"sql"`
		Database    string `json:"database"`
		MaxRows     int    `json:"max_rows"`
		Wake        bool   `json:"wake"`
		WakeTimeout string `json:"wake_timeout"`
	}
	if !decode(w, r, &in) {
		return
	}
	in.Database = strings.TrimSpace(in.Database)
	if err := domain.ValidateDatabaseName(in.Database); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	timeout, err := parseWakeTimeout(in.WakeTimeout)
	if err != nil {
		fail(w, err)
		return
	}
	if s.Providers == nil {
		writeError(w, http.StatusServiceUnavailable, "not_initialized", "queries are not available on this node")
		return
	}
	b, err := svc.GetBranch(r.Context(), n)
	if err == nil && b.Status != domain.BranchReady {
		if in.Wake {
			if s.remote(b.Node) {
				body, _ := json.Marshal(in)
				r.Header.Del("Content-Length")
				r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
				if s.forward(w, r, b.Node) {
					return
				}
			}
			b, err = s.wakeBranch(r.Context(), r, svc, n, "query", timeout)
		} else {
			err = domain.ErrConflict
		}
	}
	if err != nil {
		fail(w, err)
		return
	}
	s.notifyBranchActivity(n)
	p, spec, err := s.providerWith(r.Context(), b.Runtime.Engine, "query")
	if err != nil {
		fail(w, err)
		return
	}
	res, err := p.Query(r.Context(), b.Instance(spec), domain.QueryRequest{Host: s.hostOf(b.Node), Database: in.Database, User: b.User, Password: b.Password, SQL: in.SQL, MaxRows: in.MaxRows})
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "query_failed", err.Error())
		return
	}
	s.touchBranchAccess(n.String())
	writeJSON(w, http.StatusOK, res)
}

// providerWith finds the runtime provider of an engine and checks the engine
// declares the feature: a missing provider or a false capability is
// ErrFeatureNotSupported (409), never a quiet fallback.
func (s *Server) providerWith(ctx context.Context, e domain.Engine, feature string) (domain.RuntimeProvider, domain.EngineSpec, error) {
	p, ok := s.Providers.Provider(e)
	if !ok {
		return nil, domain.EngineSpec{}, domain.FeatureNotSupported(feature)
	}
	spec, err := p.Describe(ctx)
	if err != nil {
		return nil, domain.EngineSpec{}, err
	}
	return p, spec, spec.Capabilities.Require(feature)
}

// Personal tokens (account page): each signed-in person makes tokens that
// act as them, e.g. for an MCP client. A token cannot make another.

func (s *Server) listMyTokens(w http.ResponseWriter, r *http.Request) {
	if !s.withTokens(w) {
		return
	}
	owner := principalOf(r).ID
	list, err := s.Tokens.ListOwned(r.Context(), owner)
	if err != nil {
		fail(w, err)
		return
	}
	type ownedRow struct {
		at   time.Time
		view tokenJSON
	}
	rows := make([]ownedRow, 0, len(list))
	for _, t := range list {
		rows = append(rows, ownedRow{at: t.CreatedAt, view: tokenView(t)})
	}
	if s.OAuth != nil {
		grants, err := s.OAuth.ListOwnedGrants(r.Context(), owner)
		if err != nil {
			fail(w, err)
			return
		}
		for _, g := range grants {
			exp := g.RefreshExpiresAt
			rows = append(rows, ownedRow{
				at: g.CreatedAt,
				view: tokenJSON{
					ID:        g.ID,
					Name:      "OAuth: " + g.ClientName,
					Scope:     g.Scope,
					CreatedAt: ts(g.CreatedAt),
					ExpiresAt: optTS(&exp),
				},
			})
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if !rows[i].at.Equal(rows[j].at) {
			return rows[i].at.Before(rows[j].at)
		}
		return rows[i].view.ID < rows[j].view.ID
	})
	out := make([]tokenJSON, len(rows))
	for i, row := range rows {
		out[i] = row.view
	}
	writeJSON(w, http.StatusOK, items(out))
}

func (s *Server) createMyToken(w http.ResponseWriter, r *http.Request) {
	if !s.withTokens(w) {
		return
	}
	p := principalOf(r)
	if slices.ContainsFunc(p.Roles, func(role string) bool { return strings.HasPrefix(role, "scope:") }) {
		writeError(w, http.StatusForbidden, "forbidden", "sign in to the console to create a personal token")
		return
	}
	var in struct {
		Name string `json:"name"`
		TTL  string `json:"ttl"`
	}
	if !decode(w, r, &in) {
		return
	}
	ttl, err := parseTTL(in.TTL)
	if err != nil {
		fail(w, err)
		return
	}
	secret, t, err := s.Tokens.CreatePersonal(r.Context(), p, in.Name, ttl)
	if err != nil {
		fail(w, err)
		return
	}
	v := tokenView(t)
	v.Token = secret
	writeJSON(w, http.StatusCreated, v)
}

func (s *Server) revokeMyToken(w http.ResponseWriter, r *http.Request) {
	if !s.withTokens(w) {
		return
	}
	id := r.PathValue("id")
	p := principalOf(r)
	if s.OAuth != nil && strings.HasPrefix(id, oauth.GrantIDPrefix) {
		if err := s.OAuth.RevokeOwnedGrant(r.Context(), p.ID, id); err != nil {
			fail(w, err)
			return
		}
		s.revokeTunnels(r.Context(), "auth:oauth:"+id, "token_revoked")
		s.audit(r, p, "oauth.token.revoke", ext.Resource{Kind: "oauth", Name: id}, ext.OutcomeOK, http.StatusNoContent)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err := s.Tokens.RevokeOwned(r.Context(), p.ID, id); err != nil {
		fail(w, err)
		return
	}
	s.revokeTunnels(r.Context(), "auth:token:"+id, "token_revoked")
	w.WriteHeader(http.StatusNoContent)
}
