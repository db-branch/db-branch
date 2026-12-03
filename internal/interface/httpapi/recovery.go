package httpapi

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/pkg/ext"
)

// The way back in. A module that handles sign-in, principals or authorization
// (the auth module) can stop answering: its process is gone or hung, or its
// licence no longer verifies. Nobody could then sign in, not even to fix the
// licence. So for the built-in admin, and only for the admin, a module that
// fails to answer is left out: the admin's own password (checked here, by
// core) still opens the console.
//
// What stays as it was:
//   - a module's answer is final. "No" (ErrUnauthenticated, ErrStopAuth,
//     ErrForbidden, a rate limit) is policy and binds the admin too; only a
//     call that fails without an answer is skipped;
//   - the admin's password is still required, and core rate-limits it;
//   - every other principal (module users, tokens, SSO) is still decided by
//     the module alone, so a module that is down never lets them through.

// answered reports whether err is a module's answer rather than a failure to
// answer.
func answered(err error) bool {
	var rl *ext.RateLimitedError
	return errors.Is(err, ext.ErrUnauthenticated) || errors.Is(err, ext.ErrStopAuth) ||
		errors.Is(err, ext.ErrForbidden) || errors.As(err, &rl)
}

func isBuiltinAdmin(id string) bool { return id == domain.AdminUserID }

// isAdminName: a name core signs the built-in admin in under ("admin" in any
// case, around spaces: the same rule as core's own sign-in).
func isAdminName(name string) bool {
	id, err := domain.ResolveUserID(name)
	return err == nil && id == domain.AdminUserID
}

// isAdminSession: the built-in admin signed in, not a token of it (a token
// carries a scope role and is the module's to judge).
func isAdminSession(p ext.Principal) bool {
	if !isBuiltinAdmin(p.ID) {
		return false
	}
	for _, r := range p.Roles {
		if strings.HasPrefix(r, "scope:") {
			return false
		}
	}
	return true
}

// fallbackKey carries a note a sign-in fills when a module was skipped.
type fallbackKey struct{}

type fallbackNote struct{ skipped atomic.Bool }

func withFallbackNote(ctx context.Context) (context.Context, *fallbackNote) {
	n := &fallbackNote{}
	return context.WithValue(ctx, fallbackKey{}, n), n
}

// moduleDownLogInterval limits how often a module failure is logged on the
// per-request steps: every request of a signed-in admin hits them.
const moduleDownLogInterval = time.Minute

// throttled: the per-request steps are logged once a minute; a sign-in always.
func (s *Server) warnModuleDown(what string, err error, throttled bool) {
	if s.Log == nil {
		return
	}
	if throttled {
		now := time.Now().UnixNano()
		last := s.moduleDownLogged.Load()
		if now-last < int64(moduleDownLogInterval) || !s.moduleDownLogged.CompareAndSwap(last, now) {
			return
		}
	}
	s.Log.Warn("a module did not answer; the built-in admin is let through on its own password", "step", what, "err", err)
}

// recoveringAuthenticator is the module authenticator, skipped for the
// built-in admin's password sign-in when it fails to answer.
type recoveringAuthenticator struct {
	next ext.Authenticator
	s    *Server
}

func (r recoveringAuthenticator) Authenticate(ctx context.Context, c ext.Credentials) (ext.Principal, error) {
	p, err := r.next.Authenticate(ctx, c)
	if err == nil || answered(err) || ctx.Err() != nil || c.Token != "" || !isAdminName(c.Username) {
		return p, err
	}
	r.s.warnModuleDown("sign-in", err, false)
	if n, ok := ctx.Value(fallbackKey{}).(*fallbackNote); ok {
		n.skipped.Store(true)
	}
	return ext.Principal{}, ext.ErrUnauthenticated // on to the admin's own password
}

// recoveringAuthorizer is the module authorizer, skipped for the built-in
// admin when it fails to answer.
type recoveringAuthorizer struct {
	next ext.Authorizer
	s    *Server
}

func (r recoveringAuthorizer) Authorize(ctx context.Context, p ext.Principal, action string, res ext.Resource) error {
	err := r.next.Authorize(ctx, p, action, res)
	if err == nil || answered(err) || ctx.Err() != nil || !isAdminSession(p) {
		return err
	}
	r.s.warnModuleDown("authorization", err, true)
	return nil
}

// resolveWithModules asks the module resolver, which may not answer for the
// built-in admin. A sign-in in progress is told (ctx), so it is recorded.
func (s *Server) resolveWithModules(ctx context.Context, p ext.Principal) (ext.Principal, error) {
	out, err := s.Ext.PrincipalResolver.ResolvePrincipal(ctx, p)
	if err == nil || answered(err) || ctx.Err() != nil || !isAdminSession(p) {
		return out, err
	}
	n, signingIn := ctx.Value(fallbackKey{}).(*fallbackNote)
	if signingIn {
		if !n.skipped.Swap(true) { // one warning per sign-in
			s.warnModuleDown("sign-in", err, false)
		}
		return p, nil
	}
	s.warnModuleDown("session check", err, true)
	return p, nil
}
