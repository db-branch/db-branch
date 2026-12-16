// Package token issues and checks API tokens: bearer credentials for API
// clients and MCP (LLM agents). A token is shown once; only its hash is kept.
package token

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/pkg/ext"
)

// ErrInvalid is returned for a token request that cannot be issued.
var ErrInvalid = errors.New("invalid token request")

// Prefix marks db-branch tokens ("dbb_<id>_<secret>").
const Prefix = "dbb_"

// Service manages tokens.
type Service struct {
	Store domain.TokenStore
	Clock func() time.Time
	// Settle is how long to wait for a token this node does not know yet: it
	// may have just been created on another node. Zero (a single node) means
	// do not wait: an unknown token is simply unknown.
	Settle time.Duration

	settlers atomic.Int32
}

// MaxSettlers caps the requests waiting for an unknown token at once, so a
// flood of bad bearer tokens cannot hold the agent's goroutines and store reads.
const MaxSettlers = 16

func random(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func hash(secret string) string {
	h := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(h[:])
}

var teamNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

// Create issues a token and returns its secret form (shown once) and record.
// ttl 0 never expires.
func (s *Service) Create(ctx context.Context, name, scope string, ttl time.Duration) (string, domain.APIToken, error) {
	return s.CreateService(ctx, name, scope, ttl, nil, "")
}

// CreateService issues a service token with optional base and team restrictions.
// Restricted tokens require ScopeBranches; omitting both keeps full backward compatibility.
func (s *Service) CreateService(ctx context.Context, name, scope string, ttl time.Duration, bases []string, team string) (string, domain.APIToken, error) {
	cleanBases, err := normalizeTokenBases(bases)
	if err != nil {
		return "", domain.APIToken{}, err
	}
	cleanTeam := strings.TrimSpace(team)
	if cleanTeam != "" && !teamNamePattern.MatchString(cleanTeam) {
		return "", domain.APIToken{}, fmt.Errorf("%w: team name %q: lowercase letters, digits and -", ErrInvalid, cleanTeam)
	}
	if (len(cleanBases) > 0 || cleanTeam != "") && scope != domain.ScopeBranches {
		return "", domain.APIToken{}, fmt.Errorf("%w: bases and team restrictions require scope %q", ErrInvalid, domain.ScopeBranches)
	}
	return s.issue(ctx, domain.APIToken{Name: name, Scope: scope, Bases: cleanBases, Team: cleanTeam}, ttl)
}

func normalizeTokenBases(bases []string) ([]string, error) {
	var out []string
	for _, raw := range bases {
		b := strings.TrimSpace(raw)
		if b == "" {
			continue
		}
		n, err := domain.ParseName(b)
		if err != nil {
			return nil, fmt.Errorf("%w: base %q: %v", ErrInvalid, b, err)
		}
		if !slices.Contains(out, n.String()) {
			out = append(out, n.String())
		}
	}
	if len(bases) > 0 && len(out) == 0 {
		return nil, fmt.Errorf("%w: bases cannot contain only empty names", ErrInvalid)
	}
	sort.Strings(out)
	return out, nil
}

// CreatePersonal issues a token that acts as p (e.g. for an MCP client):
// branches scope only, never with p's admin role. Tokens and anonymous or
// socket callers cannot have one.
func (s *Service) CreatePersonal(ctx context.Context, p ext.Principal, name string, ttl time.Duration) (string, domain.APIToken, error) {
	if p.ID == "" || p.ID == "anonymous" || p.ID == "local" || strings.HasPrefix(p.ID, "token:") || slices.ContainsFunc(p.Roles, func(r string) bool { return strings.HasPrefix(r, "scope:") }) {
		return "", domain.APIToken{}, fmt.Errorf("%w: sign in to the console to create a personal token", ErrInvalid)
	}
	owner := p.Name
	if owner == "" {
		owner = p.ID
	}
	return s.issue(ctx, domain.APIToken{Name: name, Scope: domain.ScopeBranches, Owner: p.ID, OwnerName: owner, OwnerRoles: personalRoles(p.Roles)}, ttl)
}

// personalRoles keeps p's non-admin, non-scope roles so personal tokens stay
// bounded by the owner's role restrictions without ever inheriting admin rights.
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

func (s *Service) issue(ctx context.Context, t domain.APIToken, ttl time.Duration) (string, domain.APIToken, error) {
	name, scope := strings.TrimSpace(t.Name), t.Scope
	if name == "" || len(name) > 64 {
		return "", domain.APIToken{}, fmt.Errorf("%w: a name of up to 64 characters is required", ErrInvalid)
	}
	if scope != domain.ScopeFull && scope != domain.ScopeBranches {
		return "", domain.APIToken{}, fmt.Errorf("%w: scope must be %q or %q", ErrInvalid, domain.ScopeFull, domain.ScopeBranches)
	}
	if ttl < 0 {
		return "", domain.APIToken{}, fmt.Errorf("%w: negative ttl", ErrInvalid)
	}
	id, secret := random(6), random(24)
	t.ID, t.Name, t.Hash, t.CreatedAt = id, name, hash(secret), s.Clock().UTC().Truncate(time.Second)
	if ttl > 0 {
		exp := t.CreatedAt.Add(ttl)
		t.ExpiresAt = &exp
	}
	if err := s.Store.PutToken(ctx, t); err != nil {
		return "", domain.APIToken{}, err
	}
	return Prefix + id + "_" + secret, t, nil
}

// List returns the tokens (hashes included; callers must not show them).
func (s *Service) List(ctx context.Context) ([]domain.APIToken, error) {
	return s.Store.ListTokens(ctx)
}

// Revoke deletes a token.
func (s *Service) Revoke(ctx context.Context, id string) error { return s.Store.DeleteToken(ctx, id) }

// ListService returns the service tokens (not tied to a person).
func (s *Service) ListService(ctx context.Context) ([]domain.APIToken, error) {
	return s.filter(ctx, func(t domain.APIToken) bool { return t.Owner == "" })
}

// ListOwned returns the personal tokens of owner (a principal ID).
func (s *Service) ListOwned(ctx context.Context, owner string) ([]domain.APIToken, error) {
	return s.filter(ctx, func(t domain.APIToken) bool { return t.Owner == owner })
}

func (s *Service) filter(ctx context.Context, keep func(domain.APIToken) bool) ([]domain.APIToken, error) {
	all, err := s.Store.ListTokens(ctx)
	out := []domain.APIToken{}
	for _, t := range all {
		if keep(t) {
			out = append(out, t)
		}
	}
	return out, err
}

// RevokeOwned deletes owner's token id (ErrNotFound if it is not theirs).
func (s *Service) RevokeOwned(ctx context.Context, owner, id string) error {
	mine, err := s.ListOwned(ctx, owner)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(mine, func(t domain.APIToken) bool { return t.ID == id }) {
		return fmt.Errorf("token %s: %w", id, domain.ErrNotFound)
	}
	return s.Store.DeleteToken(ctx, id)
}

// RevokeByOwner deletes every personal token belonging to owner.
// An empty owner is a no-op so service tokens (Owner == "") are never touched.
// Email-based auth module principals ("user:<email>") match case-insensitively
// because the auth module normalizes emails to lowercase on delete.
func (s *Service) RevokeByOwner(ctx context.Context, owner string) error {
	if owner == "" {
		return nil
	}
	isEmailUser := strings.HasPrefix(owner, "user:")
	_, err := s.deleteMatching(ctx, func(t domain.APIToken) bool {
		if t.Owner == owner {
			return true
		}
		return isEmailUser && strings.HasPrefix(t.Owner, "user:") && strings.EqualFold(t.Owner, owner)
	})
	return err
}

// SweepExpired deletes tokens at or past ExpiresAt (matching Authenticate)
// and returns how many were removed.
func (s *Service) SweepExpired(ctx context.Context) (int, error) {
	now := s.now()
	return s.deleteMatching(ctx, func(t domain.APIToken) bool {
		return t.ExpiresAt != nil && !now.Before(*t.ExpiresAt)
	})
}

func (s *Service) now() time.Time {
	if s.Clock == nil {
		return time.Now()
	}
	return s.Clock()
}

func (s *Service) deleteMatching(ctx context.Context, match func(domain.APIToken) bool) (int, error) {
	all, err := s.Store.ListTokens(ctx)
	if err != nil {
		return 0, err
	}
	var deleted int
	var errs []error
	for _, t := range all {
		if !match(t) {
			continue
		}
		if err := s.Store.DeleteToken(ctx, t.ID); err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				continue
			}
			errs = append(errs, err)
			continue
		}
		deleted++
	}
	return deleted, errors.Join(errs...)
}

// Authenticate implements ext.Authenticator for bearer tokens.
func (s *Service) Authenticate(ctx context.Context, c ext.Credentials) (ext.Principal, error) {
	rest, ok := strings.CutPrefix(c.Token, Prefix)
	if !ok {
		return ext.Principal{}, ext.ErrUnauthenticated
	}
	id, secret, ok := strings.Cut(rest, "_")
	if !ok {
		return ext.Principal{}, ext.ErrUnauthenticated
	}
	t, found, err := s.find(ctx, id)
	if err != nil {
		return ext.Principal{}, err
	}
	if found {
		if subtle.ConstantTimeCompare([]byte(t.Hash), []byte(hash(secret))) != 1 {
			return ext.Principal{}, fmt.Errorf("%w: unknown token", ext.ErrUnauthenticated)
		}
		if t.ExpiresAt != nil && !s.Clock().Before(*t.ExpiresAt) {
			return ext.Principal{}, fmt.Errorf("%w: token %s expired", ext.ErrUnauthenticated, t.Name)
		}
		if t.Owner != "" {
			// A personal token acts as its owner (with non-admin roles), within its scope.
			roles := append([]string{"scope:" + t.Scope}, personalRoles(t.OwnerRoles)...)
			return ext.Principal{ID: t.Owner, Name: t.OwnerName, Roles: roles}, nil
		}
		roles := []string{"scope:" + t.Scope}
		if t.Scope == domain.ScopeBranches {
			for _, b := range t.Bases {
				roles = append(roles, ext.BaseRolePrefix+b)
			}
			if t.Team != "" {
				roles = append(roles, ext.TeamRolePrefix+t.Team)
			}
		}
		return ext.Principal{ID: "token:" + t.ID, Name: t.Name, Roles: roles}, nil
	}
	return ext.Principal{}, fmt.Errorf("%w: unknown token", ext.ErrUnauthenticated)
}

// find looks a token up, waiting up to Settle for one not replicated yet.
func (s *Service) find(ctx context.Context, id string) (domain.APIToken, bool, error) {
	deadline := time.Now().Add(s.Settle)
	waiting := false
	defer func() {
		if waiting {
			s.settlers.Add(-1)
		}
	}()
	for {
		list, err := s.Store.ListTokens(ctx)
		if err != nil {
			return domain.APIToken{}, false, err
		}
		for _, t := range list {
			if t.ID == id {
				return t, true, nil
			}
		}
		if !time.Now().Before(deadline) {
			return domain.APIToken{}, false, nil
		}
		if !waiting {
			if s.settlers.Add(1) > MaxSettlers {
				s.settlers.Add(-1)
				return domain.APIToken{}, false, nil
			}
			waiting = true
		}
		select {
		case <-ctx.Done():
			return domain.APIToken{}, false, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Scoped is the OSS authorizer for token scopes: a "branches" token may only
// perform the actions explicitly listed in branchesAllowed.
type Scoped struct{}

// branchesAllowed lists the canonical actions a "branches"-scoped token may
// perform, plus legacy action aliases from W-22 so old UI checks and rollouts
// receive the same decision.
var branchesAllowed = map[string]bool{
	"branch.read":              true,
	"branch.create":            true,
	"branch.extend":            true,
	"branch.delete":            true,
	"branch.reset":             true,
	"branch.pause":             true,
	"branch.resume":            true,
	"branch.update":            true, // legacy alias for branch.pause / branch.resume
	"branch.fork":              true,
	"branch.recreate":          true,
	"branch.checkpoint.read":   true,
	"branch.checkpoint":        true,
	"branch.restore":           true,
	"branch.checkpoint.delete": true,
	"branch.checkpoint_delete": true, // legacy alias for branch.checkpoint.delete
	"branch.upgrade":           true,
	"branch.merge":             true,
	"branch.connect":           true,
	"branch.tunnel":            true,
	"tunnel.read":              true,
	"tunnel.revoke":            true,
	"branch.query":             true,
	"base.read":                true,
	"base.public":              true,
	"runtime.read":             true,
	"operation.read":           true,
	"event.read":               true,
	"capability.read":          true,
	"metrics.read":             true,
	"usage.read":               true,
	"account.preference.read":  true,
	"account.token.read":       true,
	"mcp.use":                  true,
}

func (Scoped) Authorize(_ context.Context, p ext.Principal, action string, _ ext.Resource) error {
	for _, r := range p.Roles {
		if r != "scope:"+domain.ScopeBranches {
			continue
		}
		if branchesAllowed[action] {
			return nil
		}
		return fmt.Errorf("%w: a %s-scoped token cannot %s", ext.ErrForbidden, domain.ScopeBranches, action)
	}
	return nil
}
