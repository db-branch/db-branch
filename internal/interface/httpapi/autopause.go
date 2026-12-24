package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/usecase/operation"
	"github.com/db-branch/db-branch/pkg/ext"
)

const (
	// DefaultWakeTimeout bounds how long wake=true waits for a paused branch to start.
	DefaultWakeTimeout = domain.DefaultWakeTimeout
	// MaxWakeTimeout caps caller-supplied wake_timeout values.
	MaxWakeTimeout  = domain.MaxWakeTimeout
	defaultWakePoll = 100 * time.Millisecond
)

// ErrWakeTimeout is returned when a branch does not reach ready within wake_timeout.
var ErrWakeTimeout = errors.New("timed out waiting for branch to start")

var errAuditUnavailable = errors.New("the change cannot be recorded in the audit log, so it was not made")

func parseIdlePauseJSON(raw json.RawMessage) (*time.Duration, error) {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return nil, nil
	}
	var str string
	if err := json.Unmarshal(raw, &str); err != nil {
		return nil, fmt.Errorf("%w: idle_pause must be a duration string (e.g. 30m), \"off\", or null", domain.ErrInvalidIdlePause)
	}
	return domain.ParseIdlePause(str)
}

func parseIdlePausePtr(s *string) (*time.Duration, error) {
	if s == nil {
		return nil, nil
	}
	return domain.ParseIdlePause(*s)
}

func formatIdlePausePtr(d *time.Duration) *string {
	if d == nil {
		return nil
	}
	s := domain.FormatIdlePause(d)
	return &s
}

func parseWakeTimeout(raw string) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return DefaultWakeTimeout, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 || d > MaxWakeTimeout {
		return 0, fmt.Errorf("%w: wake_timeout must be a positive duration up to %s", ext.ErrInvalid, MaxWakeTimeout)
	}
	return d, nil
}

func parseWakeQuery(r *http.Request) (bool, time.Duration, error) {
	rawWake := strings.TrimSpace(r.URL.Query().Get("wake"))
	wake := false
	if rawWake != "" {
		b, err := strconv.ParseBool(rawWake)
		if err != nil {
			return false, 0, fmt.Errorf("%w: wake must be true or false", ext.ErrInvalid)
		}
		wake = b
	}
	timeout, err := parseWakeTimeout(r.URL.Query().Get("wake_timeout"))
	if err != nil {
		return false, 0, err
	}
	return wake, timeout, nil
}

func (s *Server) notifyBranchReady(n domain.Name) {
	if s.OnBranchReady != nil {
		s.OnBranchReady(n)
	}
}

func (s *Server) notifyBranchActivity(n domain.Name) {
	if s.OnBranchActivity != nil {
		s.OnBranchActivity(n)
	}
}

func (s *Server) recordBranchActivity(n domain.Name) {
	s.touchBranchAccess(n.String())
	s.notifyBranchActivity(n)
}

func (s *Server) wakePollInterval() time.Duration {
	if s.WakePoll > 0 {
		return s.WakePoll
	}
	return defaultWakePoll
}

type wakeState struct {
	started     bool
	wasIdle     bool
	sawResuming bool
}

func (s *Server) wakeBranch(ctx context.Context, r *http.Request, svc Branches, n domain.Name, trigger string, timeout time.Duration) (domain.Branch, error) {
	if timeout <= 0 {
		timeout = DefaultWakeTimeout
	}
	wctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	p := principalOf(r)
	if err := s.authorizer().Authorize(ctx, p, "branch.resume", ext.Resource{Kind: "branch", Name: n.String()}); err != nil {
		return domain.Branch{}, err
	}
	var st wakeState

	for {
		prevStarted := st.started
		b, done, err := s.stepWakeBranch(wctx, r, p, svc, n, trigger, &st)
		if err != nil || done {
			return b, err
		}
		if !prevStarted && st.started {
			if err := wctx.Err(); err != nil {
				return b, s.wakeErr(wctx, err)
			}
			continue
		}
		select {
		case <-wctx.Done():
			return b, s.wakeErr(wctx, wctx.Err())
		case <-time.After(s.wakePollInterval()):
		}
	}
}

func (s *Server) stepWakeBranch(wctx context.Context, r *http.Request, p ext.Principal, svc Branches, n domain.Name, trigger string, st *wakeState) (domain.Branch, bool, error) {
	b, err := svc.GetBranch(wctx, n)
	if err != nil {
		return b, false, s.wakeErr(wctx, err)
	}
	switch b.Status {
	case domain.BranchReady:
		if st.started {
			s.auditWakeSuccess(r, p, n, trigger, st.wasIdle)
		}
		s.notifyBranchReady(n)
		return b, true, nil
	case domain.BranchPaused:
		return b, false, s.handleWakePaused(wctx, r, p, svc, n, b, trigger, st)
	case domain.BranchPausing:
		return b, false, nil
	case domain.BranchResuming:
		st.sawResuming = true
		return b, false, nil
	default:
		return b, false, fmt.Errorf("%w: branch %s is %s", domain.ErrConflict, n, b.Status)
	}
}

func (s *Server) handleWakePaused(wctx context.Context, r *http.Request, p ext.Principal, svc Branches, n domain.Name, b domain.Branch, trigger string, st *wakeState) error {
	if (st.started || st.sawResuming) && b.Error != "" {
		return fmt.Errorf("%w: %s", domain.ErrConflict, b.Error)
	}
	if st.started {
		return nil
	}
	st.wasIdle = b.PausedReason == domain.PausedReasonIdle
	err := s.startWakeResume(wctx, r, p, svc, n, trigger, st.wasIdle)
	if err == nil {
		st.started = true
		return nil
	}
	if errors.Is(err, domain.ErrInUse) {
		st.sawResuming = true
		return nil
	}
	return s.wakeErr(wctx, err)
}

func (s *Server) wakeErr(wctx context.Context, err error) error {
	if errors.Is(err, context.DeadlineExceeded) && wctx.Err() == context.DeadlineExceeded {
		return ErrWakeTimeout
	}
	return err
}

func (s *Server) startWakeResume(ctx context.Context, r *http.Request, p ext.Principal, svc Branches, n domain.Name, trigger string, wasIdle bool) error {
	action := "branch.resume"
	if wasIdle {
		action = "branch.auto_resume"
	}
	if s.auditFailClosed(ctx) && p.ID != LocalPrincipal.ID {
		meta := map[string]string{"trigger": trigger}
		if wasIdle {
			meta["reason"] = domain.PausedReasonIdle
		}
		if err := s.recordMeta(r, p, action, ext.Resource{Kind: "branch", Name: n.String()}, ext.OutcomeAttempt, http.StatusAccepted, meta); err != nil {
			return fmt.Errorf("%w: %v", errAuditUnavailable, err)
		}
	}
	op, err := s.Ops.StartAs(p.ID, "branch.resume", operation.Target{Resource: "branch", Name: n.String()},
		func(opCtx context.Context, report func(string)) error {
			_, rerr := svc.ResumeBranch(opCtx, n, report)
			s.publishBranch(opCtx, svc, n)
			if rerr == nil {
				s.notifyBranchReady(n)
			}
			return rerr
		})
	if err != nil {
		return err
	}
	return s.waitWakeOperation(ctx, op.ID)
}

func (s *Server) waitWakeOperation(ctx context.Context, id string) error {
	for {
		op, err := s.Ops.Get(id)
		if err != nil {
			return err
		}
		switch op.State {
		case operation.Succeeded:
			return nil
		case operation.Failed:
			return fmt.Errorf("%w: %s", domain.ErrConflict, op.Error)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(s.wakePollInterval()):
		}
	}
}

func (s *Server) auditWakeSuccess(r *http.Request, p ext.Principal, n domain.Name, trigger string, wasIdle bool) {
	action := "branch.resume"
	meta := map[string]string{"trigger": trigger}
	if wasIdle {
		action = "branch.auto_resume"
		meta["reason"] = domain.PausedReasonIdle
	}
	s.auditMeta(r, p, action, ext.Resource{Kind: "branch", Name: n.String()}, ext.OutcomeOK, http.StatusOK, meta)
}
