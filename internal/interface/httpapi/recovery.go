package httpapi

import (
	"context"
	"errors"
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

// fallbackKey carries a note a sign-in fills when a module was skipped.
type fallbackKey struct{}

type fallbackNote struct{ skipped atomic.Bool }

func withFallbackNote(ctx context.Context) (context.Context, *fallbackNote) {
	n := &fallbackNote{}
	return context.WithValue(ctx, fallbackKey{}, n), n
}

// moduleDownLogInterval limits how often a module failure is logged: every
// request of a signed-in admin hits it.
const moduleDownLogInterval = time.Minute

func (s *Server) warnModuleDown(what string, err error) {
	if s.Log == nil {
		return
	}
	now := time.Now().UnixNano()
	last := s.moduleDownLogged.Load()
	if now-last < int64(moduleDownLogInterval) || !s.moduleDownLogged.CompareAndSwap(last, now) {
		return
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
	if err == nil || answered(err) || c.Token != "" || !isBuiltinAdmin(c.Username) {
		return p, err
	}
	r.s.warnModuleDown("sign-in", err)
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
	if err == nil || answered(err) || !isBuiltinAdmin(p.ID) {
		return err
	}
	r.s.warnModuleDown("authorization", err)
	return nil
}

// resolveWithModules asks the module resolver, which may not answer for the
// built-in admin.
func (s *Server) resolveWithModules(ctx context.Context, p ext.Principal) (ext.Principal, error) {
	out, err := s.Ext.PrincipalResolver.ResolvePrincipal(ctx, p)
	if err == nil || answered(err) || !isBuiltinAdmin(p.ID) {
		return out, err
	}
	s.warnModuleDown("session check", err)
	return p, nil
}
