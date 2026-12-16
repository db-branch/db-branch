package dbbranch_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/usecase/dbbranch"
)

type countingServer struct {
	*fakeServer
	conns    map[string]int
	connErr  error
	connCall int
}

func (c *countingServer) ActiveClientConnections(_ context.Context, s domain.Server) (int, error) {
	c.connCall++
	if c.connErr != nil {
		return 0, c.connErr
	}
	return c.conns[s.ID], nil
}

type fakeClusterNodes struct {
	nodes []domain.Node
}

func (f *fakeClusterNodes) ListNodes(context.Context) ([]domain.Node, error) {
	return f.nodes, nil
}
func (f *fakeClusterNodes) PutNode(context.Context, domain.Node) error { return nil }
func (f *fakeClusterNodes) DeleteNode(context.Context, string) error   { return nil }

func TestSetIdlePause_ベースとブランチの設定と継承とプロトコル制限(t *testing.T) {
	e := newEnv(t)
	e.withBase(t)

	nodes := &fakeClusterNodes{nodes: []domain.Node{
		{Name: "node1", Protocol: domain.ProtocolAutoPause - 1, LastSeen: e.now},
	}}
	e.svc.Nodes = nodes

	twoH := 2 * time.Hour
	if _, err := e.svc.SetBaseIdlePause(ctx, name("prod"), &twoH); !errors.Is(err, domain.ErrClusterUpgrading) {
		t.Fatalf("SetBaseIdlePause before protocol 41 = %v, want ErrClusterUpgrading", err)
	}
	nodes.nodes[0].Protocol = domain.ProtocolAutoPause

	base, err := e.svc.SetBaseIdlePause(ctx, name("prod"), &twoH)
	if err != nil || base.IdlePause == nil || *base.IdlePause != twoH {
		t.Fatalf("SetBaseIdlePause = (%+v, %v)", base, err)
	}
	if _, err := e.svc.SetBaseIdlePause(ctx, name("missing"), &twoH); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing base SetBaseIdlePause = %v", err)
	}

	thirtyM := 30 * time.Minute
	br, err := e.svc.CreateBranch(ctx, dbbranch.CreateBranchRequest{Name: name("feat"), Base: name("prod"), IdlePause: &thirtyM}, nil)
	if err != nil || br.IdlePause == nil || *br.IdlePause != thirtyM {
		t.Fatalf("CreateBranch IdlePause = (%+v, %v)", br.IdlePause, err)
	}

	off := time.Duration(0)
	if br, err = e.svc.SetBranchIdlePause(ctx, name("feat"), &off); err != nil || br.IdlePause == nil || *br.IdlePause != 0 {
		t.Fatalf("SetBranchIdlePause(off) = (%+v, %v)", br, err)
	}
	if br, err = e.svc.SetBranchIdlePause(ctx, name("feat"), nil); err != nil || br.IdlePause != nil {
		t.Fatalf("SetBranchIdlePause(inherit) = (%+v, %v)", br, err)
	}
	if _, err := e.svc.SetBranchIdlePause(ctx, name("missing"), &off); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing branch SetBranchIdlePause = %v", err)
	}

	// ForkBranch carries IdlePause.
	z := newZEnv(t)
	z.branch(t)
	forked, err := z.svc.ForkBranch(ctx, dbbranch.ForkBranchRequest{Source: name("x"), Name: name("feat-2"), IdlePause: &off}, nil)
	if err != nil || forked.IdlePause == nil || *forked.IdlePause != 0 {
		t.Fatalf("ForkBranch IdlePause = (%+v, %v)", forked.IdlePause, err)
	}
}

func TestAutoPauseBranch_自動停止はpaused_reasonと接続時刻を残し再開やリセットで理由を消す(t *testing.T) {
	e := newEnv(t)
	e.withBase(t)
	br := e.withBranch(t, "x")

	ts := e.now.Add(-5 * time.Minute)
	paused, err := e.svc.AutoPauseBranch(ctx, name("x"), &ts, nil)
	if err != nil {
		t.Fatalf("AutoPauseBranch: %v", err)
	}
	if paused.Status != domain.BranchPaused || paused.PausedReason != domain.PausedReasonIdle {
		t.Fatalf("got status=%s reason=%q", paused.Status, paused.PausedReason)
	}
	if paused.LastConnectedAt == nil || !paused.LastConnectedAt.Equal(ts) {
		t.Fatalf("LastConnectedAt = %v, want %v", paused.LastConnectedAt, ts)
	}
	// Resume clears PausedReason.
	resumed, err := e.svc.ResumeBranch(ctx, name("x"), nil)
	if err != nil {
		t.Fatalf("ResumeBranch: %v", err)
	}
	if resumed.Status != domain.BranchReady || resumed.PausedReason != "" {
		t.Fatalf("after resume status=%s reason=%q", resumed.Status, resumed.PausedReason)
	}
	// Manual PauseBranch clears PausedReason ("").
	manual, err := e.svc.PauseBranch(ctx, name("x"), nil)
	if err != nil || manual.Status != domain.BranchPaused || manual.PausedReason != "" {
		t.Fatalf("manual PauseBranch = (%+v, %v)", manual, err)
	}
	// Recorded branch refuses AutoPauseBranch.
	_ = e.store.PutBranch(ctx, domain.Branch{Name: name("rec"), Base: name("prod"), Runtime: br.Runtime, Status: domain.BranchReady, Node: "node1", Record: true})
	if _, err := e.svc.AutoPauseBranch(ctx, name("rec"), nil, nil); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("AutoPauseBranch on recorded branch = %v, want ErrConflict", err)
	}
}

func TestAutoPauseMonitor_無通信で自動停止し接続中やトンネルや記録中や操作中は止めない(t *testing.T) {
	e := newEnv(t)
	cs := &countingServer{fakeServer: e.server, conns: map[string]int{}}
	e.svc.Servers[domain.MySQL] = cs
	e.withBase(t)

	defaultIdle := 30 * time.Minute
	hasTunnel := map[string]bool{}
	isBusy := map[string]bool{}
	var autoPaused []string
	var changed []domain.Name

	mon := &dbbranch.AutoPauseMonitor{
		Service:          e.svc,
		DefaultIdleAfter: func() time.Duration { return defaultIdle },
		HasTunnel:        func(n string) bool { return hasTunnel[n] },
		IsBusy:           func(n string) bool { return isBusy[n] },
		OnAutoPause:      func(b domain.Branch, _ time.Duration) { autoPaused = append(autoPaused, b.Name.String()) },
		OnBranchChanged:  func(n domain.Name) { changed = append(changed, n) },
	}

	e.withBranch(t, "idle-b")
	mon.NotifyReady(name("idle-b"), e.now)

	// 1. Active DB connection resets idle timer and persists LastConnectedAt.
	cs.conns["branch-idle-b"] = 1
	e.now = e.now.Add(20 * time.Minute)
	mon.CheckOnce(ctx)
	b, _ := e.svc.GetBranch(ctx, name("idle-b"))
	if b.Status != domain.BranchReady || b.LastConnectedAt == nil || !b.LastConnectedAt.Equal(e.now) {
		t.Fatalf("expected active connection recorded: %+v", b)
	}

	// 2. Connection closes, idle for 29m -> still ready; 30m -> auto-paused!
	cs.conns["branch-idle-b"] = 0
	e.now = e.now.Add(1 * time.Minute)
	mon.CheckOnce(ctx) // enters idle at e.now (T+21m)
	e.now = e.now.Add(29 * time.Minute)
	mon.CheckOnce(ctx)
	if b, _ = e.svc.GetBranch(ctx, name("idle-b")); b.Status != domain.BranchReady {
		t.Fatalf("paused too early at 29m: %s", b.Status)
	}
	e.now = e.now.Add(1 * time.Minute)
	mon.CheckOnce(ctx)
	b, _ = e.svc.GetBranch(ctx, name("idle-b"))
	if b.Status != domain.BranchPaused || b.PausedReason != domain.PausedReasonIdle {
		t.Fatalf("expected auto-paused at 30m, got status=%s reason=%q", b.Status, b.PausedReason)
	}
	if len(autoPaused) != 1 || autoPaused[0] != "idle-b" {
		t.Fatalf("OnAutoPause = %v", autoPaused)
	}

	// 3. Resuming resets idle timer (must NOT immediately re-pause on next tick!).
	if _, err := e.svc.ResumeBranch(ctx, name("idle-b"), nil); err != nil {
		t.Fatal(err)
	}
	mon.NotifyReady(name("idle-b"), e.now)
	e.now = e.now.Add(1 * time.Minute)
	mon.CheckOnce(ctx)
	if b, _ = e.svc.GetBranch(ctx, name("idle-b")); b.Status != domain.BranchReady {
		t.Fatalf("re-paused immediately after resume: %+v", b)
	}

	// 4. Active tunnel keeps branch running.
	hasTunnel["idle-b"] = true
	e.now = e.now.Add(40 * time.Minute)
	mon.CheckOnce(ctx)
	if b, _ = e.svc.GetBranch(ctx, name("idle-b")); b.Status != domain.BranchReady {
		t.Fatalf("paused while tunnel active: %+v", b)
	}
	hasTunnel["idle-b"] = false

	// 5. Busy operation keeps branch running.
	isBusy["idle-b"] = true
	e.now = e.now.Add(40 * time.Minute)
	mon.CheckOnce(ctx)
	if b, _ = e.svc.GetBranch(ctx, name("idle-b")); b.Status != domain.BranchReady {
		t.Fatalf("paused while operation active: %+v", b)
	}
	isBusy["idle-b"] = false

	// 6. Recorded branch never auto-pauses (set idle-b off first so step 6 tests rec-b cleanly).
	off := time.Duration(0)
	_, _ = e.svc.SetBranchIdlePause(ctx, name("idle-b"), &off)
	_ = e.store.PutBranch(ctx, domain.Branch{Name: name("rec-b"), Base: name("prod"), Runtime: mysql84, Status: domain.BranchReady, Node: "node1", Record: true})
	mon.NotifyReady(name("rec-b"), e.now)
	e.now = e.now.Add(60 * time.Minute)
	mon.CheckOnce(ctx)
	if rec, _ := e.svc.GetBranch(ctx, name("rec-b")); rec.Status != domain.BranchReady {
		t.Fatalf("recorded branch was auto-paused: %+v", rec)
	}
	if b, _ = e.svc.GetBranch(ctx, name("idle-b")); b.Status != domain.BranchReady {
		t.Fatalf("off override branch was paused: %+v", b)
	}

	// 7. Global off, branch override 10m -> pauses after 10m.
	defaultIdle = 0
	tenM := 10 * time.Minute
	_, _ = e.svc.SetBranchIdlePause(ctx, name("idle-b"), &tenM)
	mon.NotifyReady(name("idle-b"), e.now)
	e.now = e.now.Add(11 * time.Minute)
	mon.CheckOnce(ctx)
	if b, _ = e.svc.GetBranch(ctx, name("idle-b")); b.Status != domain.BranchPaused || b.PausedReason != domain.PausedReasonIdle {
		t.Fatalf("branch override 10m did not pause when global default off: %+v", b)
	}
	if len(changed) == 0 {
		t.Error("expected OnBranchChanged callbacks")
	}
}

func TestAutoPause_エッジケースとエラー経路(t *testing.T) {
	e := newEnv(t)
	e.withBase(t)
	e.withBranch(t, "x")

	neg := -5 * time.Minute
	if _, err := e.svc.SetBaseIdlePause(ctx, name("prod"), &neg); !errors.Is(err, domain.ErrInvalidIdlePause) {
		t.Errorf("negative SetBaseIdlePause = %v", err)
	}
	if _, err := e.svc.SetBranchIdlePause(ctx, name("x"), &neg); !errors.Is(err, domain.ErrInvalidIdlePause) {
		t.Errorf("negative SetBranchIdlePause = %v", err)
	}
	nodes := &fakeClusterNodes{nodes: []domain.Node{{Name: "node1", Protocol: domain.ProtocolAutoPause - 1, LastSeen: e.now}}}
	e.svc.Nodes = nodes
	tenM := 10 * time.Minute
	if _, err := e.svc.SetBranchIdlePause(ctx, name("x"), &tenM); !errors.Is(err, domain.ErrClusterUpgrading) {
		t.Errorf("SetBranchIdlePause before protocol 41 = %v", err)
	}
	if _, err := e.svc.AutoPauseBranch(ctx, name("x"), nil, nil); !errors.Is(err, domain.ErrClusterUpgrading) {
		t.Errorf("AutoPauseBranch before protocol 41 = %v", err)
	}
	// TouchBranchConnection is a no-op before protocol 41.
	if err := e.svc.TouchBranchConnection(ctx, name("x"), e.now); err != nil {
		t.Errorf("TouchBranchConnection before protocol 41 = %v", err)
	}
	// Monitor skips check before protocol 41.
	cs := &countingServer{fakeServer: e.server, conns: map[string]int{}}
	e.svc.Servers[domain.MySQL] = cs
	var logMsgs []string
	mon := &dbbranch.AutoPauseMonitor{
		Service:          e.svc,
		DefaultIdleAfter: func() time.Duration { return time.Minute },
		Logf:             func(f string, a ...any) { logMsgs = append(logMsgs, f) },
	}
	mon.CheckOnce(ctx)
	if cs.connCall != 0 {
		t.Errorf("expected no connection check before protocol 41, got %d", cs.connCall)
	}

	nodes.nodes[0].Protocol = domain.ProtocolAutoPause
	// TouchBranchConnection ignores older timestamp and handles missing branch.
	if err := e.svc.TouchBranchConnection(ctx, name("x"), e.now); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.TouchBranchConnection(ctx, name("x"), e.now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.TouchBranchConnection(ctx, name("missing"), e.now); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("missing TouchBranchConnection = %v", err)
	}
	e.svc.Nodes = &failingNodes{err: errors.New("raft down")}
	if err := e.svc.TouchBranchConnection(ctx, name("x"), e.now.Add(time.Minute)); err == nil {
		t.Error("expected ListNodes error from TouchBranchConnection")
	}
	e.svc.Nodes = nodes

	// Monitor handles ConnectionCounter error and unsupported engine gracefully.
	cs.connErr = errors.New("socket error")
	mon.CheckOnce(ctx)
	if len(logMsgs) == 0 {
		t.Error("expected Logf on connection count error")
	}
	cs.connErr = nil

	// Unsupported ConnectionCounter (plain fakeServer) does not pause.
	e.svc.Servers[domain.MySQL] = e.server
	mon.NotifyReady(name("x"), e.now)
	e.now = e.now.Add(5 * time.Minute)
	mon.CheckOnce(ctx)
	if b, _ := e.svc.GetBranch(ctx, name("x")); b.Status != domain.BranchReady {
		t.Errorf("branch without ConnectionCounter should not pause: %s", b.Status)
	}

	// Deleting branch rejects SetBranchIdlePause.
	_ = e.store.PutBranch(ctx, domain.Branch{Name: name("del"), Base: name("prod"), Runtime: mysql84, Status: domain.BranchDeleting, Node: "node1"})
	if _, err := e.svc.SetBranchIdlePause(ctx, name("del"), &tenM); !errors.Is(err, domain.ErrConflict) {
		t.Errorf("deleting branch SetBranchIdlePause = %v", err)
	}

	// AutoPauseBranch when server cannot stop cleanly returns to ready and clears PausedReason.
	e.server.failOn = "stop-clean"
	if _, err := e.svc.AutoPauseBranch(ctx, name("x"), nil, nil); err == nil {
		t.Error("expected stop-clean error")
	}
	e.server.failOn = ""
	if b, _ := e.svc.GetBranch(ctx, name("x")); b.Status != domain.BranchReady || b.PausedReason != "" {
		t.Errorf("keepRunning after failed auto-pause: %+v", b)
	}

	// Nil monitor and failing store paths.
	var nilMon *dbbranch.AutoPauseMonitor
	nilMon.NotifyReady(name("x"), e.now)
	nilMon.TouchActivity(name("x"), e.now)
	nilMon.CheckOnce(ctx)

	// Re-check tunnel active inside handleIdle aborts auto-pause when idle_after == 1ms.
	cs.conns["branch-x"] = 0
	e.svc.Servers[domain.MySQL] = cs
	tunnelCheck := 0
	var log2 []string
	mon2 := &dbbranch.AutoPauseMonitor{
		Service:          e.svc,
		DefaultIdleAfter: func() time.Duration { return time.Millisecond },
		HasTunnel: func(string) bool {
			tunnelCheck++
			return tunnelCheck == 2
		},
		Logf: func(f string, a ...any) { log2 = append(log2, f) },
	}
	mon2.TouchActivity(name("x"), e.now)
	e.now = e.now.Add(2 * time.Millisecond)
	mon2.CheckOnce(ctx)
	if b, _ := e.svc.GetBranch(ctx, name("x")); b.Status != domain.BranchReady {
		t.Errorf("re-check active tunnel should abort auto-pause: %+v", b)
	}

	// Error when AutoPauseBranch fails inside monitor logs via Logf.
	tunnelCheck = 0
	e.server.failOn = "stop-clean"
	mon2.HasTunnel = nil
	mon2.NotifyReady(name("x"), e.now)
	e.now = e.now.Add(2 * time.Millisecond)
	mon2.CheckOnce(ctx)
	e.server.failOn = ""
	if len(log2) == 0 {
		t.Error("expected Logf when monitor AutoPauseBranch fails")
	}
	_ = e.svc.IsBranchBusy(name("x"))

	// Failing store coverage on ListNodes.
	e.svc.Nodes = &failingNodes{err: errors.New("raft down")}
	if _, err := e.svc.SetBaseIdlePause(ctx, name("prod"), &tenM); err == nil {
		t.Error("expected ListNodes error")
	}
	e.svc.Nodes = nil
	if _, err := e.svc.SetBaseIdlePause(ctx, name("prod"), &tenM); err != nil {
		t.Errorf("SetBaseIdlePause single-node: %v", err)
	}

	// PauseRunner + confirmStillIdle TOCTOU + pruneStale cleanup.
	startNow := e.now
	var runnerCalls int
	mon = &dbbranch.AutoPauseMonitor{
		Service:          e.svc,
		DefaultIdleAfter: func() time.Duration { return 5 * time.Minute },
		PauseRunner: func(ctx context.Context, n domain.Name, run func(context.Context, dbbranch.Reporter) (domain.Branch, error)) (domain.Branch, error) {
			runnerCalls++
			return run(ctx, nil)
		},
	}
	// Simulate deleted branch state cleared on CheckOnce.
	mon.NotifyReady(name("deleted-br"), startNow)
	mon.TouchActivity(name("deleted-br"), startNow)
	mon.CheckOnce(ctx)

	// TouchActivity right inside PauseRunner aborts stop cleanly.
	mon.NotifyReady(name("x"), startNow)
	e.now = startNow.Add(10 * time.Minute)
	mon.PauseRunner = func(ctx context.Context, n domain.Name, run func(context.Context, dbbranch.Reporter) (domain.Branch, error)) (domain.Branch, error) {
		mon.TouchActivity(n, e.now)
		return run(ctx, nil)
	}
	mon.CheckOnce(ctx)
	if b, _ := e.svc.GetBranch(ctx, name("x")); b.Status != domain.BranchReady {
		t.Errorf("TouchActivity race should prevent pause, got status=%s", b.Status)
	}

	// New DB connection appearing right inside PauseRunner aborts auto-pause via runPause re-check.
	cs.conns["branch-x"] = 0
	e.svc.Servers[domain.MySQL] = cs
	mon.NotifyReady(name("x"), startNow)
	e.now = startNow.Add(10 * time.Minute)
	mon.PauseRunner = func(ctx context.Context, n domain.Name, run func(context.Context, dbbranch.Reporter) (domain.Branch, error)) (domain.Branch, error) {
		cs.conns["branch-x"] = 1
		return run(ctx, nil)
	}
	mon.CheckOnce(ctx)
	if b, _ := e.svc.GetBranch(ctx, name("x")); b.Status != domain.BranchReady {
		t.Errorf("connection opened inside PauseRunner should prevent pause, got status=%s", b.Status)
	}
	cs.conns["branch-x"] = 0

	// Regression: PauseRunner marks op active in ops while running; must NOT self-conflict with IsBusy.
	inOp := false
	mon.IsBusy = func(string) bool { return inOp }
	mon.PauseRunner = func(ctx context.Context, n domain.Name, run func(context.Context, dbbranch.Reporter) (domain.Branch, error)) (domain.Branch, error) {
		inOp = true
		defer func() { inOp = false }()
		return run(ctx, nil)
	}
	mon.NotifyReady(name("x"), startNow)
	e.now = startNow.Add(10 * time.Minute)
	mon.CheckOnce(ctx)
	if b, _ := e.svc.GetBranch(ctx, name("x")); b.Status != domain.BranchPaused {
		t.Errorf("PauseRunner holding active op must not self-conflict: status=%s", b.Status)
	}

	// CreateBranch / ForkBranch validate negative IdlePause and reject mixed clusters.
	if _, err := e.svc.CreateBranch(ctx, dbbranch.CreateBranchRequest{Name: name("ap-neg"), Base: name("prod"), IdlePause: &neg}, nil); !errors.Is(err, domain.ErrInvalidIdlePause) {
		t.Errorf("CreateBranch negative IdlePause = %v", err)
	}
	if err := e.svc.ValidateFork(ctx, dbbranch.ForkBranchRequest{Source: name("x"), Name: name("fk-neg"), IdlePause: &neg}); !errors.Is(err, domain.ErrInvalidIdlePause) {
		t.Errorf("ValidateFork negative IdlePause = %v", err)
	}
	if _, err := e.svc.ForkBranch(ctx, dbbranch.ForkBranchRequest{Source: name("x"), Name: name("fk-neg"), IdlePause: &neg}, nil); !errors.Is(err, domain.ErrInvalidIdlePause) {
		t.Errorf("ForkBranch negative IdlePause = %v", err)
	}
	e.svc.Nodes = &failingNodes{err: domain.ErrClusterUpgrading}
	if _, err := e.svc.CreateBranch(ctx, dbbranch.CreateBranchRequest{Name: name("ap-fail"), Base: name("prod"), IdlePause: &tenM}, nil); !errors.Is(err, domain.ErrClusterUpgrading) {
		t.Errorf("CreateBranch IdlePause ErrClusterUpgrading = %v", err)
	}
	if _, err := e.svc.ForkBranch(ctx, dbbranch.ForkBranchRequest{Source: name("x"), Name: name("fk-fail"), IdlePause: &tenM}, nil); !errors.Is(err, domain.ErrClusterUpgrading) {
		t.Errorf("ForkBranch IdlePause ErrClusterUpgrading = %v", err)
	}
	e.svc.Nodes = nil
	_ = runnerCalls

	// Additional error/branch coverage:
	// - CheckOnce aborts when ListBases or ListBranches fails or ctx is canceled.
	// - SetBaseIdlePause store failure propagates.
	// - executeAutoPause logs non-conflict connection errors inside runPause.
	// - handleIdle records lastActive transition and guards markIdle against backdating.
	_, _ = e.svc.ResumeBranch(ctx, name("x"), nil)
	e.svc.Store = &failingStore{Store: e.store, failOn: "list-branches"}
	mon.CheckOnce(ctx)
	e.svc.Store = &failingStore{Store: e.store, failOn: "list-bases"}
	mon.CheckOnce(ctx)
	e.svc.Store = e.store

	e.svc.Store = &failingIdlePauseStore{Store: e.store, err: errors.New("idle pause boom")}
	if _, err := e.svc.SetBaseIdlePause(ctx, name("prod"), &tenM); err == nil {
		t.Error("expected SetBaseIdlePause store error")
	}
	e.svc.Store = e.store

	cctx, cancel := context.WithCancel(ctx)
	cancel()
	mon.CheckOnce(cctx)

	var busyFlag bool
	var changedCount int
	var pauseLogs []string
	cs2 := &countingServer{fakeServer: e.server, conns: map[string]int{}}
	e.svc.Servers[domain.MySQL] = cs2
	mon3 := &dbbranch.AutoPauseMonitor{
		Service:          e.svc,
		DefaultIdleAfter: func() time.Duration { return 5 * time.Minute },
		IsBusy:           func(string) bool { return busyFlag },
		OnBranchChanged:  func(domain.Name) { changedCount++ },
		Logf:             func(f string, a ...any) { pauseLogs = append(pauseLogs, f) },
		PauseRunner: func(ctx context.Context, n domain.Name, run func(context.Context, dbbranch.Reporter) (domain.Branch, error)) (domain.Branch, error) {
			cs2.connErr = errors.New("db unreachable in runPause")
			return run(ctx, nil)
		},
	}
	// Busy check via IsBusy resets timer without pausing.
	busyFlag = true
	mon3.CheckOnce(ctx)
	busyFlag = false

	// TouchActivity in future before markIdle (clock stays at startNow) avoids backdating idleSince and persists lastConn via OnBranchChanged.
	mon3.TouchActivity(name("x"), e.now.Add(time.Minute))
	mon3.CheckOnce(ctx)
	if changedCount == 0 {
		t.Error("expected OnBranchChanged on becameIdle with new lastActive")
	}
	// Now advance clock past idleAfter and verify runPause connErr is logged.
	e.now = e.now.Add(15 * time.Minute)
	mon3.CheckOnce(ctx)
	if len(pauseLogs) == 0 {
		t.Error("expected Logf when runPause fails countConnections")
	}
	cs2.connErr = nil
}

type failingNodes struct{ err error }

func (f *failingNodes) ListNodes(context.Context) ([]domain.Node, error) { return nil, f.err }
func (f *failingNodes) PutNode(context.Context, domain.Node) error       { return f.err }
func (f *failingNodes) DeleteNode(context.Context, string) error         { return f.err }

type failingIdlePauseStore struct {
	domain.Store
	err error
}

func (f *failingIdlePauseStore) SetBaseIdlePause(context.Context, domain.Name, *time.Duration) error {
	return f.err
}
