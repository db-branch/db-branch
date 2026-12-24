package systemd_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/systemd"
)

type fakeRunner struct {
	mu          sync.Mutex
	calls       []string
	activeState string
	isActive    string
	result      string
	journal     string
	fail        map[string]error
	onCall      func(call string)
}

func newFakeRunner() *fakeRunner {
	return &fakeRunner{
		activeState: "active",
		isActive:    "active",
		result:      "success",
	}
}

func (r *fakeRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	call := name + " " + strings.Join(args, " ")
	r.calls = append(r.calls, call)
	onCall := r.onCall
	r.mu.Unlock()

	if onCall != nil {
		onCall(call)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	for prefix, err := range r.fail {
		if strings.HasPrefix(call, prefix) {
			return nil, err
		}
	}
	switch {
	case strings.HasPrefix(call, "systemctl start"):
		r.activeState = "active"
		r.isActive = "active"
	case strings.HasPrefix(call, "systemctl stop"), strings.HasPrefix(call, "systemctl kill"):
		r.activeState = "inactive"
		r.isActive = "inactive"
	case strings.HasPrefix(call, "systemctl show --property=ActiveState"):
		return []byte(r.activeState + "\n"), nil
	case strings.HasPrefix(call, "systemctl show --property=Result"):
		return []byte(r.result + "\n"), nil
	case strings.HasPrefix(call, "systemctl is-active"):
		if r.isActive == "active" {
			return []byte("active\n"), nil
		}
		return nil, errors.New("exit status 3")
	case strings.HasPrefix(call, "journalctl"):
		return []byte(r.journal), nil
	}
	return nil, nil
}

func (r *fakeRunner) has(prefix string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.calls {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

func TestDaemonReload_runsSystemctlDaemonReload(t *testing.T) {
	r := newFakeRunner()
	if err := systemd.DaemonReload(context.Background(), r); err != nil {
		t.Fatalf("DaemonReload: %v", err)
	}
	if !r.has("systemctl daemon-reload") {
		t.Fatalf("calls = %v", r.calls)
	}
	r.fail = map[string]error{"systemctl daemon-reload": errors.New("bus down")}
	if err := systemd.DaemonReload(context.Background(), r); err == nil || !strings.Contains(err.Error(), "daemon-reload") {
		t.Fatalf("err = %v", err)
	}
}

func TestActiveState_Exited_Running_Result_Journal(t *testing.T) {
	r := newFakeRunner()
	u := systemd.Unit{Run: r, Name: "db-branch-test@a.service", ID: "a"}
	ctx := context.Background()

	st, err := u.ActiveState(ctx)
	if err != nil || st != "active" {
		t.Fatalf("ActiveState = (%q, %v)", st, err)
	}
	if u.Exited(ctx) {
		t.Fatal("active unit reported Exited")
	}
	if ok, err := u.Running(ctx); err != nil || !ok {
		t.Fatalf("active unit Running = (%v, %v)", ok, err)
	}

	r.activeState = "failed"
	r.isActive = "failed"
	if !u.Exited(ctx) {
		t.Fatal("failed unit should be Exited")
	}
	if ok, err := u.Running(ctx); err != nil || ok {
		t.Fatalf("failed unit Running = (%v, %v)", ok, err)
	}

	r.activeState = "inactive"
	if !u.Exited(ctx) {
		t.Fatal("inactive unit should be Exited")
	}

	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if ok, err := u.Running(cctx); ok || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Running = (%v, %v)", ok, err)
	}
	if _, err := u.ActiveState(cctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ActiveState = %v", err)
	}
	r.fail = map[string]error{"systemctl show --property=ActiveState": errors.New("dbus err")}
	if _, err := u.ActiveState(ctx); err == nil {
		t.Fatal("expected error from ActiveState")
	}

	r.fail = nil
	r.result = "exit-code"
	if res, err := u.Result(ctx); err != nil || res != "exit-code" {
		t.Fatalf("Result = (%q, %v)", res, err)
	}
	if _, err := u.Result(cctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Result = %v", err)
	}
	r.fail = map[string]error{"systemctl show --property=Result": errors.New("dbus err")}
	if _, err := u.Result(ctx); err == nil || !strings.Contains(err.Error(), "check a shutdown result") {
		t.Fatalf("Result err = %v", err)
	}

	r.fail = nil
	r.journal = "line1\nline2\n"
	if got := u.Journal(ctx, 10); got != "line1\nline2" {
		t.Fatalf("Journal = %q", got)
	}
	if got := u.Journal(ctx, 0); got != "" {
		t.Fatalf("Journal(0) = %q", got)
	}
	if got := u.JournalFresh(cctx, 5); got != "line1\nline2" {
		t.Fatalf("JournalFresh = %q", got)
	}
}

func TestHealth_mapsActiveStateAndReadyProbe(t *testing.T) {
	r := newFakeRunner()
	u := systemd.Unit{Run: r, Name: "db-branch-test@a.service", ID: "a"}
	ctx := context.Background()

	r.activeState = "active"
	if h, err := u.Health(ctx, func(context.Context) bool { return false }); err != nil || h != domain.HealthStarting {
		t.Fatalf("active not ready = (%v, %v)", h, err)
	}
	if h, err := u.Health(ctx, func(context.Context) bool { return true }); err != nil || h != domain.HealthReady {
		t.Fatalf("active ready = (%v, %v)", h, err)
	}
	for _, st := range []string{"activating", "reloading"} {
		r.activeState = st
		if h, err := u.Health(ctx, func(context.Context) bool { t.Fatal("probe called while starting"); return true }); err != nil || h != domain.HealthStarting {
			t.Fatalf("%s = (%v, %v)", st, h, err)
		}
	}
	for _, st := range []string{"inactive", "failed", "deactivating"} {
		r.activeState = st
		if h, err := u.Health(ctx, nil); err != nil || h != domain.HealthStopped {
			t.Fatalf("%s = (%v, %v)", st, h, err)
		}
	}
	r.fail = map[string]error{"systemctl show --property=ActiveState": errors.New("dbus err")}
	if h, err := u.Health(ctx, nil); err == nil || h != domain.HealthStopped {
		t.Fatalf("err = (%v, %v)", h, err)
	}
}

func TestKillAndRemove_runExpectedSystemctlCommands(t *testing.T) {
	r := newFakeRunner()
	u := systemd.Unit{Run: r, Name: "db-branch-test@a.service", ID: "a"}
	ctx := context.Background()

	u.Kill(ctx)
	for _, want := range []string{
		"systemctl kill --signal=SIGKILL db-branch-test@a.service",
		"systemctl stop db-branch-test@a.service",
		"systemctl reset-failed db-branch-test@a.service",
	} {
		if !r.has(want) {
			t.Errorf("Kill missing %q in %v", want, r.calls)
		}
	}

	// Kill still runs stop and reset-failed even when ctx is already cancelled.
	rCancel := newFakeRunner()
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	uCancel := systemd.Unit{Run: rCancel, Name: "db-branch-test@a.service", ID: "a"}
	uCancel.Kill(cctx)
	if !rCancel.has("systemctl stop db-branch-test@a.service") || !rCancel.has("systemctl reset-failed db-branch-test@a.service") {
		t.Errorf("Kill with cancelled ctx skipped cleanup: %v", rCancel.calls)
	}

	r2 := newFakeRunner()
	u2 := systemd.Unit{Run: r2, Name: "db-branch-test@a.service", ID: "a"}
	u2.Remove(ctx)
	if r2.has("systemctl kill") || !r2.has("systemctl stop db-branch-test@a.service") || !r2.has("systemctl reset-failed db-branch-test@a.service") {
		t.Errorf("Remove calls = %v", r2.calls)
	}
}

func TestStartAndWait_handlesSuccessImmediateFailureExitedTimeoutAndCancel(t *testing.T) {
	ctx := context.Background()

	t.Run("nil Ready and zero Timeout/PollInterval succeed immediately", func(t *testing.T) {
		r := newFakeRunner()
		u := systemd.Unit{Run: r, Name: "db-branch-test@a.service", ID: "a"}
		out, err := u.StartAndWait(ctx, systemd.StartOptions{})
		if err != nil || out != "" || !r.has("systemctl start db-branch-test@a.service") {
			t.Fatalf("got (%q, %v), calls = %v", out, err, r.calls)
		}
	})

	t.Run("success after poll", func(t *testing.T) {
		r := newFakeRunner()
		u := systemd.Unit{Run: r, Name: "db-branch-test@a.service", ID: "a"}
		probes := 0
		out, err := u.StartAndWait(ctx, systemd.StartOptions{
			Timeout:      time.Second,
			PollInterval: time.Millisecond,
			Ready: func(context.Context) bool {
				probes++
				return probes >= 2
			},
		})
		if err != nil || out != "" {
			t.Fatalf("StartAndWait = (%q, %v)", out, err)
		}
	})

	t.Run("pre-cancelled", func(t *testing.T) {
		r := newFakeRunner()
		u := systemd.Unit{Run: r, Name: "db-branch-test@a.service", ID: "a"}
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		_, err := u.StartAndWait(cctx, systemd.StartOptions{Timeout: time.Second})
		if !errors.Is(err, context.Canceled) || r.has("systemctl start") {
			t.Fatalf("err = %v, calls = %v", err, r.calls)
		}
	})

	t.Run("immediate systemctl start failure attaches log", func(t *testing.T) {
		r := newFakeRunner()
		r.fail = map[string]error{"systemctl start": errors.New("exit status 5")}
		r.journal = "unit not found"
		u := systemd.Unit{Run: r, Name: "db-branch-test@a.service", ID: "a"}
		out, err := u.StartAndWait(ctx, systemd.StartOptions{Timeout: time.Second})
		if err == nil || !strings.Contains(err.Error(), "unit not found") || out != "unit not found" {
			t.Fatalf("got (%q, %v)", out, err)
		}
	})

	t.Run("exited during startup", func(t *testing.T) {
		r := newFakeRunner()
		r.journal = "fatal config error"
		r.onCall = func(call string) {
			if strings.HasPrefix(call, "systemctl show --property=ActiveState") {
				r.mu.Lock()
				r.activeState = "failed"
				r.mu.Unlock()
			}
		}
		u := systemd.Unit{Run: r, Name: "db-branch-test@a.service", ID: "a"}
		out, err := u.StartAndWait(ctx, systemd.StartOptions{
			Timeout:      time.Second,
			PollInterval: time.Millisecond,
			Ready:        func(context.Context) bool { return false },
			WrapExited:   func(e error) error { return fmt.Errorf("wrapped: %w", e) },
		})
		if err == nil || !strings.Contains(err.Error(), "wrapped:") || !strings.Contains(err.Error(), "stopped while starting") || out != "fatal config error" {
			t.Fatalf("got (%q, %v)", out, err)
		}
	})

	t.Run("immediate systemctl start failure with empty log", func(t *testing.T) {
		r := newFakeRunner()
		r.fail = map[string]error{"systemctl start": errors.New("exit status 5")}
		u := systemd.Unit{Run: r, Name: "db-branch-test@a.service"}
		out, err := u.StartAndWait(ctx, systemd.StartOptions{Timeout: time.Second})
		if err == nil || !strings.Contains(err.Error(), "start db-branch-test@a.service") || out != "" {
			t.Fatalf("got (%q, %v)", out, err)
		}
	})

	t.Run("custom FailureOutput and cancel during Ready", func(t *testing.T) {
		r := newFakeRunner()
		u := systemd.Unit{Run: r, Name: "db-branch-test@a.service", ID: "a"}
		cctx, cancel := context.WithCancel(ctx)
		out, err := u.StartAndWait(cctx, systemd.StartOptions{
			Timeout:       time.Minute,
			PollInterval:  time.Millisecond,
			Ready:         func(context.Context) bool { cancel(); return false },
			FailureOutput: func(context.Context) string { return "custom" },
		})
		if !errors.Is(err, context.Canceled) || out != "" {
			t.Fatalf("got (%q, %v)", out, err)
		}
		out, err = u.StartAndWait(ctx, systemd.StartOptions{
			Timeout:       10 * time.Millisecond,
			PollInterval:  time.Millisecond,
			Ready:         func(context.Context) bool { return false },
			FailureOutput: func(context.Context) string { return "custom log" },
		})
		if err == nil || out != "custom log" || !strings.Contains(err.Error(), "custom log") {
			t.Fatalf("got (%q, %v)", out, err)
		}
	})

	t.Run("caller ctx deadline exceeded still gathers diagnostic output", func(t *testing.T) {
		r := newFakeRunner()
		r.journal = "parent deadline log"
		u := systemd.Unit{Run: r, Name: "db-branch-test@a.service", ID: "a"}
		dctx, dcancel := context.WithTimeout(ctx, 15*time.Millisecond)
		defer dcancel()
		out, err := u.StartAndWait(dctx, systemd.StartOptions{
			Timeout:      time.Minute,
			PollInterval: 5 * time.Second,
			Ready:        func(context.Context) bool { return false },
		})
		if !errors.Is(err, context.DeadlineExceeded) || out != "parent deadline log" {
			t.Fatalf("got (%q, %v)", out, err)
		}
	})

	t.Run("timeout stops aborted unit", func(t *testing.T) {
		r := newFakeRunner()
		r.journal = "still booting"
		u := systemd.Unit{Run: r, Name: "db-branch-test@a.service", ID: "a"}
		out, err := u.StartAndWait(ctx, systemd.StartOptions{
			Timeout:      15 * time.Millisecond,
			PollInterval: time.Millisecond,
			Ready:        func(context.Context) bool { return false },
		})
		if err == nil || !strings.Contains(err.Error(), "did not become ready") || out != "still booting" {
			t.Fatalf("got (%q, %v)", out, err)
		}
		if !r.has("systemctl stop db-branch-test@a.service") || !r.has("systemctl reset-failed db-branch-test@a.service") {
			t.Fatalf("aborted unit not stopped: %v", r.calls)
		}
	})

	t.Run("cancel mid-wait falls back to SIGKILL when stop fails", func(t *testing.T) {
		r := newFakeRunner()
		r.fail = map[string]error{"systemctl stop": errors.New("stop hung")}
		u := systemd.Unit{Run: r, Name: "db-branch-test@a.service", ID: "a"}
		cctx, cancel := context.WithCancel(ctx)
		timer := time.AfterFunc(15*time.Millisecond, cancel)
		defer timer.Stop()

		_, err := u.StartAndWait(cctx, systemd.StartOptions{
			Timeout:      time.Minute,
			PollInterval: 5 * time.Second,
			Ready:        func(context.Context) bool { return false },
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if !r.has("systemctl kill --signal=SIGKILL db-branch-test@a.service") {
			t.Fatalf("expected SIGKILL fallback: %v", r.calls)
		}
	})

	t.Run("cancel during systemctl start stops aborted unit", func(t *testing.T) {
		r := newFakeRunner()
		cctx, cancel := context.WithCancel(ctx)
		r.onCall = func(call string) {
			if strings.HasPrefix(call, "systemctl start") {
				cancel()
			}
		}
		u := systemd.Unit{Run: r, Name: "db-branch-test@a.service", ID: "a"}
		_, err := u.StartAndWait(cctx, systemd.StartOptions{Timeout: time.Minute})
		if !errors.Is(err, context.Canceled) || !r.has("systemctl stop db-branch-test@a.service") {
			t.Fatalf("err = %v, calls = %v", err, r.calls)
		}
	})
}

func TestStop_checksActiveStateResultAndShutdownVerification(t *testing.T) {
	ctx := context.Background()

	t.Run("clean stop active unit", func(t *testing.T) {
		r := newFakeRunner()
		u := systemd.Unit{Run: r, Name: "db-branch-test@a.service", ID: "a"}
		quiesced, verified, wasStopped := false, false, true
		err := u.Stop(ctx, domain.StopClean, systemd.StopOptions{
			Quiesce: func(context.Context) error { quiesced = true; return nil },
			VerifyShutdown: func(_ context.Context, alreadyStopped bool) error {
				verified = true
				wasStopped = alreadyStopped
				return nil
			},
		})
		if err != nil || !quiesced || !verified || wasStopped || !r.has("systemctl stop") {
			t.Fatalf("err=%v quiesced=%v verified=%v wasStopped=%v calls=%v", err, quiesced, verified, wasStopped, r.calls)
		}
	})

	t.Run("already stopped verifies result before VerifyShutdown", func(t *testing.T) {
		r := newFakeRunner()
		r.activeState = "inactive"
		r.result = "signal"
		u := systemd.Unit{Run: r, Name: "db-branch-test@a.service", ID: "a"}
		verified := false
		err := u.Stop(ctx, domain.StopClean, systemd.StopOptions{
			VerifyShutdown: func(context.Context, bool) error { verified = true; return nil },
			UncleanDetail:  func(context.Context) string { return "killed by oom" },
		})
		if !errors.Is(err, domain.ErrUncleanShutdown) || !strings.Contains(err.Error(), "result=signal") || !strings.Contains(err.Error(), "killed by oom") {
			t.Fatalf("err = %v", err)
		}
		if verified {
			t.Fatal("VerifyShutdown should not run when systemd Result != success")
		}
		if r.has("systemctl stop") {
			t.Fatal("should not stop already-inactive unit")
		}
	})

	t.Run("already stopped passes alreadyStopped=true to VerifyShutdown", func(t *testing.T) {
		r := newFakeRunner()
		r.activeState = "inactive"
		u := systemd.Unit{Run: r, Name: "db-branch-test@a.service", ID: "a"}
		var gotStopped bool
		err := u.Stop(ctx, domain.StopClean, systemd.StopOptions{
			VerifyShutdown: func(_ context.Context, alreadyStopped bool) error {
				gotStopped = alreadyStopped
				return nil
			},
		})
		if err != nil || !gotStopped {
			t.Fatalf("err=%v gotStopped=%v", err, gotStopped)
		}
	})

	t.Run("immediate stop on inactive unit is a no-op", func(t *testing.T) {
		r := newFakeRunner()
		r.activeState = "failed"
		u := systemd.Unit{Run: r, Name: "db-branch-test@a.service", ID: "a"}
		if err := u.Stop(ctx, domain.StopImmediate, systemd.StopOptions{}); err != nil {
			t.Fatalf("err = %v", err)
		}
		if len(r.calls) != 1 {
			t.Fatalf("unexpected calls: %v", r.calls)
		}
	})

	t.Run("immediate stop on activating unit kills it and propagates cancel", func(t *testing.T) {
		r := newFakeRunner()
		r.activeState = "activating"
		u := systemd.Unit{Run: r, Name: "db-branch-test@a.service", ID: "a"}
		if err := u.Stop(ctx, domain.StopImmediate, systemd.StopOptions{}); err != nil {
			t.Fatalf("err = %v", err)
		}
		if !r.has("systemctl kill --signal=SIGKILL") {
			t.Fatalf("calls = %v", r.calls)
		}

		cctx, cancel := context.WithCancel(ctx)
		r2 := newFakeRunner()
		r2.activeState = "activating"
		r2.onCall = func(call string) {
			if strings.HasPrefix(call, "systemctl kill") {
				cancel()
			}
		}
		u2 := systemd.Unit{Run: r2, Name: "db-branch-test@a.service", ID: "a"}
		if err := u2.Stop(cctx, domain.StopImmediate, systemd.StopOptions{}); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled immediate Stop = %v", err)
		}
		if !r2.has("systemctl stop") || !r2.has("systemctl reset-failed") {
			t.Fatalf("Kill skipped cleanup after cancel: %v", r2.calls)
		}
	})

	t.Run("deactivating state still runs Quiesce and stop on StopClean", func(t *testing.T) {
		r := newFakeRunner()
		r.activeState = "deactivating"
		u := systemd.Unit{Run: r, Name: "db-branch-test@a.service", ID: "a"}
		quiesced := false
		if err := u.Stop(ctx, domain.StopClean, systemd.StopOptions{
			Quiesce: func(context.Context) error { quiesced = true; return nil },
		}); err != nil {
			t.Fatalf("err = %v", err)
		}
		if !quiesced || !r.has("systemctl stop") {
			t.Fatalf("quiesced=%v calls=%v", quiesced, r.calls)
		}
	})

	t.Run("pre-cancelled and error propagation", func(t *testing.T) {
		r := newFakeRunner()
		u := systemd.Unit{Run: r, Name: "db-branch-test@a.service", ID: "a"}
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		if err := u.Stop(cctx, domain.StopClean, systemd.StopOptions{}); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled Stop = %v", err)
		}

		r.fail = map[string]error{"systemctl show --property=ActiveState": errors.New("dbus err")}
		if err := u.Stop(ctx, domain.StopClean, systemd.StopOptions{}); err == nil || !strings.Contains(err.Error(), "check a:") {
			t.Fatalf("ActiveState err = %v", err)
		}

		r.fail = map[string]error{"systemctl stop": errors.New("busy")}
		if err := u.Stop(ctx, domain.StopClean, systemd.StopOptions{}); err == nil || !strings.Contains(err.Error(), "stop a:") {
			t.Fatalf("stop err = %v", err)
		}

		r.fail = nil
		r.activeState = "active"
		if err := u.Stop(ctx, domain.StopClean, systemd.StopOptions{
			Quiesce: func(context.Context) error { return errors.New("quiesce failed") },
		}); err == nil || !strings.Contains(err.Error(), "quiesce failed") {
			t.Fatalf("quiesce err = %v", err)
		}

		qctx, qcancel := context.WithCancel(ctx)
		if err := u.Stop(qctx, domain.StopClean, systemd.StopOptions{
			Quiesce: func(context.Context) error { qcancel(); return errors.New("aborted") },
		}); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled quiesce err = %v", err)
		}

		sctx, scancel := context.WithCancel(ctx)
		r.onCall = func(call string) {
			if strings.HasPrefix(call, "systemctl stop") {
				scancel()
			}
		}
		r.fail = map[string]error{"systemctl stop": errors.New("killed")}
		if err := u.Stop(sctx, domain.StopClean, systemd.StopOptions{}); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled stop err = %v", err)
		}
	})

	t.Run("verifyStopped with empty UncleanDetail omits colon", func(t *testing.T) {
		r := newFakeRunner()
		r.activeState = "inactive"
		r.result = "exit-code"
		u := systemd.Unit{Run: r, Name: "db-branch-test@a.service", ID: "a"}
		err := u.Stop(ctx, domain.StopClean, systemd.StopOptions{
			UncleanDetail: func(context.Context) string { return "" },
		})
		if !errors.Is(err, domain.ErrUncleanShutdown) || strings.HasSuffix(err.Error(), ": ") {
			t.Fatalf("err = %q", err)
		}
	})
}
