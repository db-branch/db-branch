// Package systemd provides shared lifecycle operations for db-branch managed
// systemd service units.
package systemd

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/retry"
)

const (
	defaultStartTimeout = 2 * time.Minute
	defaultPollInterval = 200 * time.Millisecond
)

// Runner executes external commands such as systemctl and journalctl.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

// Unit manages a single systemd service unit.
type Unit struct {
	Run  Runner
	Name string
	ID   string
}

// StartOptions configures Unit.StartAndWait.
// Zero Timeout/PollInterval fall back to sensible defaults; nil Ready returns
// as soon as systemctl start succeeds.
type StartOptions struct {
	Timeout       time.Duration
	PollInterval  time.Duration
	Ready         func(ctx context.Context) bool
	FailureOutput func(ctx context.Context) string
	WrapExited    func(err error) error
}

// StopOptions configures Unit.Stop for StopClean.
// VerifyShutdown receives alreadyStopped=true when the unit was already
// inactive or failed before Stop was called.
type StopOptions struct {
	Quiesce        func(ctx context.Context) error
	VerifyShutdown func(ctx context.Context, alreadyStopped bool) error
	UncleanDetail  func(ctx context.Context) string
}

// DaemonReload reloads systemd unit definitions.
func DaemonReload(ctx context.Context, run Runner) error {
	if _, err := run.Run(ctx, "systemctl", "daemon-reload"); err != nil {
		return fmt.Errorf("daemon-reload: %w", err)
	}
	return nil
}

func (u Unit) label() string {
	if u.ID != "" {
		return u.ID
	}
	return u.Name
}

// ActiveState returns the unit's systemd ActiveState property.
func (u Unit) ActiveState(ctx context.Context) (string, error) {
	out, err := u.Run.Run(ctx, "systemctl", "show", "--property=ActiveState", "--value", u.Name)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// Exited reports whether the unit has stopped (failed or inactive).
func (u Unit) Exited(ctx context.Context) bool {
	st, err := u.ActiveState(ctx)
	return err == nil && (st == "failed" || st == "inactive")
}

// Running reports whether the unit is active. Non-zero exit from is-active on
// an inactive/failed unit is normal and returns (false, nil); context errors
// are propagated.
func (u Unit) Running(ctx context.Context) (bool, error) {
	out, err := u.Run.Run(ctx, "systemctl", "is-active", u.Name)
	if err != nil && ctx.Err() != nil {
		return false, ctx.Err()
	}
	return strings.TrimSpace(string(out)) == "active", nil
}

// Health maps systemd's ActiveState and a readiness probe to domain.HealthState.
func (u Unit) Health(ctx context.Context, ready func(context.Context) bool) (domain.HealthState, error) {
	st, err := u.ActiveState(ctx)
	if err != nil {
		return domain.HealthStopped, err
	}
	switch st {
	case "active":
		if ready != nil && ready(ctx) {
			return domain.HealthReady, nil
		}
		return domain.HealthStarting, nil
	case "activating", "reloading":
		return domain.HealthStarting, nil
	default:
		return domain.HealthStopped, nil
	}
}

// Journal returns the last n lines from journalctl for the unit.
func (u Unit) Journal(ctx context.Context, lines int) string {
	if lines <= 0 {
		return ""
	}
	out, _ := u.Run.Run(ctx, "journalctl", "-u", u.Name, "-n", strconv.Itoa(lines), "--no-pager", "-o", "cat")
	return strings.TrimSpace(string(out))
}

// JournalFresh returns the last n journal lines using a fresh 5s context so
// cancelled or expired caller contexts still gather diagnostic output.
func (u Unit) JournalFresh(ctx context.Context, lines int) string {
	logCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return u.Journal(logCtx, lines)
}

// Result returns the unit's systemd Result property.
func (u Unit) Result(ctx context.Context) (string, error) {
	out, err := u.Run.Run(ctx, "systemctl", "show", "--property=Result", "--value", u.Name)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("check %s shutdown result: %w", u.label(), err)
	}
	return strings.TrimSpace(string(out)), nil
}

// Kill forcefully terminates the unit with SIGKILL and clears any failed state,
// using bounded detached step contexts so caller cancellation cannot leave a
// half-cleaned failed unit behind.
func (u Unit) Kill(ctx context.Context) {
	base := context.WithoutCancel(ctx)
	_ = u.runTimeout(base, 10*time.Second, "systemctl", "kill", "--signal=SIGKILL", u.Name)
	_ = u.runTimeout(base, 10*time.Second, "systemctl", "stop", u.Name)
	_ = u.runTimeout(base, 10*time.Second, "systemctl", "reset-failed", u.Name)
}

// Remove stops the unit and resets any failed state before deleting files.
func (u Unit) Remove(ctx context.Context) {
	_, _ = u.Run.Run(ctx, "systemctl", "stop", u.Name)
	_, _ = u.Run.Run(ctx, "systemctl", "reset-failed", u.Name)
}

func (u Unit) runTimeout(base context.Context, d time.Duration, name string, args ...string) error {
	c, cancel := context.WithTimeout(base, d)
	defer cancel()
	_, err := u.Run.Run(c, name, args...)
	return err
}

// StopAborted stops a unit whose start was cancelled or timed out, using a
// fresh context per command so one slow stop cannot starve SIGKILL/reset-failed.
func (u Unit) StopAborted(ctx context.Context) {
	base := context.WithoutCancel(ctx)
	if err := u.runTimeout(base, 30*time.Second, "systemctl", "stop", u.Name); err != nil {
		_ = u.runTimeout(base, 10*time.Second, "systemctl", "kill", "--signal=SIGKILL", u.Name)
		_ = u.runTimeout(base, 10*time.Second, "systemctl", "stop", u.Name)
	}
	_ = u.runTimeout(base, 10*time.Second, "systemctl", "reset-failed", u.Name)
}

// StartAndWait starts the unit and waits until opts.Ready reports true.
// It returns diagnostic output alongside any start failure.
func (u Unit) StartAndWait(ctx context.Context, opts StartOptions) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("start %s: %w", u.label(), err)
	}
	if opts.Timeout <= 0 {
		opts.Timeout = defaultStartTimeout
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = defaultPollInterval
	}
	waitCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()
	if _, err := u.Run.Run(waitCtx, "systemctl", "start", u.Name); err != nil {
		if ctx.Err() != nil || waitCtx.Err() != nil {
			return u.abortStart(ctx, opts)
		}
		out := u.failureOutput(ctx, opts)
		if out == "" {
			return "", fmt.Errorf("start %s: %w", u.label(), err)
		}
		return out, fmt.Errorf("start %s: %w: %s", u.label(), err, out)
	}
	if opts.Ready == nil {
		return "", nil
	}
	return u.pollStart(ctx, waitCtx, opts)
}

func (u Unit) pollStart(ctx, waitCtx context.Context, opts StartOptions) (string, error) {
	for {
		if opts.Ready(waitCtx) {
			return "", nil
		}
		if ctx.Err() != nil || waitCtx.Err() != nil {
			return u.abortStart(ctx, opts)
		}
		if u.Exited(waitCtx) {
			out := u.failureOutput(ctx, opts)
			err := domain.StartFailure(u.label(), out)
			if opts.WrapExited != nil {
				err = opts.WrapExited(err)
			}
			return out, err
		}
		if err := retry.Sleep(waitCtx, opts.PollInterval); err != nil {
			return u.abortStart(ctx, opts)
		}
	}
}

func (u Unit) abortStart(ctx context.Context, opts StartOptions) (string, error) {
	if err := ctx.Err(); err != nil {
		var out string
		if errors.Is(err, context.DeadlineExceeded) {
			out = u.failureOutput(ctx, opts)
		}
		u.StopAborted(ctx)
		return out, fmt.Errorf("start %s: %w", u.label(), err)
	}
	out := u.failureOutput(ctx, opts)
	u.StopAborted(ctx)
	return out, fmt.Errorf("%s did not become ready within %s: %s", u.label(), opts.Timeout, out)
}

func (u Unit) failureOutput(ctx context.Context, opts StartOptions) string {
	logCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if opts.FailureOutput != nil {
		return opts.FailureOutput(logCtx)
	}
	return u.Journal(logCtx, 20)
}

// Stop stops the unit according to mode. For StopClean, even an already-stopped
// unit is verified via systemd Result and opts.VerifyShutdown so callers never
// treat a crashed unit as cleanly stopped.
func (u Unit) Stop(ctx context.Context, mode domain.StopMode, opts StopOptions) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	state, err := u.ActiveState(ctx)
	if err != nil {
		return fmt.Errorf("check %s: %w", u.label(), err)
	}
	if state == "inactive" || state == "failed" {
		if mode == domain.StopImmediate {
			return nil
		}
		return u.verifyStopped(ctx, true, opts)
	}
	if mode == domain.StopImmediate {
		u.Kill(ctx)
		return ctx.Err()
	}
	return u.stopClean(ctx, opts)
}

func (u Unit) stopClean(ctx context.Context, opts StopOptions) error {
	if opts.Quiesce != nil {
		if err := opts.Quiesce(ctx); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
	}
	if _, err := u.Run.Run(ctx, "systemctl", "stop", u.Name); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("stop %s: %w", u.label(), ctx.Err())
		}
		return fmt.Errorf("stop %s: %w", u.label(), err)
	}
	return u.verifyStopped(ctx, false, opts)
}

// verifyStopped checks systemd's unit Result before running engine-level
// verification so abnormal unit termination fails fast with the unit result.
func (u Unit) verifyStopped(ctx context.Context, alreadyStopped bool, opts StopOptions) error {
	res, err := u.Result(ctx)
	if err != nil {
		return err
	}
	if res != "success" {
		if opts.UncleanDetail != nil {
			if d := opts.UncleanDetail(ctx); d != "" {
				return fmt.Errorf("%w: %s (result=%s): %s", domain.ErrUncleanShutdown, u.label(), res, d)
			}
		}
		return fmt.Errorf("%w: %s (result=%s)", domain.ErrUncleanShutdown, u.label(), res)
	}
	if opts.VerifyShutdown != nil {
		return opts.VerifyShutdown(ctx, alreadyStopped)
	}
	return nil
}
