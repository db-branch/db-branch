package dbbranch_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/usecase/dbbranch"
)

func TestForkBranch_ReplayNote指定時は保守モードで再生してから通常起動し失敗時は子を消す(t *testing.T) {
	z := newZEnv(t)
	z.history(t) // sets up branch "x" with checkpoints c1, c2

	var phases []string
	var afterCalls []struct {
		br   domain.Branch
		note string
		spec domain.Server
	}
	z.svc.AfterRestore = func(_ context.Context, br domain.Branch, note string) error {
		last := z.server.started[len(z.server.started)-1]
		afterCalls = append(afterCalls, struct {
			br   domain.Branch
			note string
			spec domain.Server
		}{br: br, note: note, spec: last})
		if !last.Maintenance {
			t.Errorf("AfterRestore must run in maintenance mode, got %+v", last)
		}
		return nil
	}

	req := dbbranch.ForkBranchRequest{
		Source:        name("x"),
		Name:          name("c"),
		Checkpoint:    "c1",
		ReplayNote:    `{"v":1,"line":0,"upto":"u:8","source_branch":"x"}`,
		CleanupOnFail: true,
	}
	child, err := z.svc.ForkBranch(ctx, req, func(p string) { phases = append(phases, p) })
	if err != nil {
		t.Fatalf("ForkBranch: %v", err)
	}
	if child.Status != domain.BranchReady || child.Record || child.ParentBranch != name("x") || child.ParentSnapshot != "ckpt-c1" {
		t.Fatalf("child = %+v", child)
	}
	if len(afterCalls) != 1 || afterCalls[0].note != req.ReplayNote || afterCalls[0].br.Name != name("c") {
		t.Fatalf("afterCalls = %+v", afterCalls)
	}
	// Non-recorded child must receive gtid_mode=ON, enforce_gtid_consistency=ON, skip_log_bin during maintenance replay.
	maintExtra := afterCalls[0].spec.Extra
	for _, want := range []string{"gtid_mode=ON", "enforce_gtid_consistency=ON", "skip_log_bin"} {
		if !slices.Contains(maintExtra, want) {
			t.Errorf("maint Extra = %v, missing %s", maintExtra, want)
		}
	}
	// Final normal start must NOT carry skip_log_bin or gtid_mode=ON (child.Record == false).
	finalStart := z.server.started[len(z.server.started)-1]
	if finalStart.Maintenance || slices.Contains(finalStart.Extra, "skip_log_bin") || slices.Contains(finalStart.Extra, "gtid_mode=ON") {
		t.Errorf("final normal start = %+v", finalStart)
	}
	if !slices.Contains(phases, "replaying") {
		t.Errorf("phases = %v, want replaying", phases)
	}
	// Parent must remain ready and untouched (no fork-* snapshot).
	p, _ := z.store.GetBranch(ctx, name("x"))
	if p.Status != domain.BranchReady {
		t.Errorf("parent status = %s", p.Status)
	}
	if snaps, _ := z.sim.SnapshotInfos(ctx, live); slices.ContainsFunc(snaps, func(s domain.SnapshotInfo) bool { return domain.IsForkSnapshot(s.Name) }) {
		t.Errorf("parent snapshots = %v, must not take fork-* snapshot", snaps)
	}

	// Recorded child uses ServerOptions (no skip_log_bin) during replay.
	z.options()
	afterCalls = nil
	reqRec := req
	reqRec.Name = name("crec")
	reqRec.Record = true
	childRec, err := z.svc.ForkBranch(ctx, reqRec, nil)
	if err != nil {
		t.Fatalf("ForkBranch recorded: %v", err)
	}
	if !childRec.Record || len(afterCalls) != 1 || slices.Contains(afterCalls[0].spec.Extra, "skip_log_bin") {
		t.Errorf("recorded child replay: rec=%v afterCalls=%+v", childRec.Record, afterCalls)
	}
}

func TestForkBranch_ReplayNote失敗時と後処理失敗時は子を完全に削除する(t *testing.T) {
	t.Run("ValidateForkはAfterRestore未設定なら断る", func(t *testing.T) {
		z := newZEnv(t)
		z.history(t)
		z.svc.AfterRestore = nil
		err := z.svc.ValidateFork(ctx, dbbranch.ForkBranchRequest{
			Source: name("x"), Name: name("c"), Checkpoint: "c1", ReplayNote: `{"v":1}`,
		})
		if err == nil || !errors.Is(err, dbbranch.ErrRecordRequired) {
			t.Fatalf("ValidateFork err = %v, want ErrRecordRequired", err)
		}
	})

	t.Run("AfterRestore失敗時は子をstoreとZFSとserverから消す", func(t *testing.T) {
		z := newZEnv(t)
		z.history(t)
		z.svc.AfterRestore = func(context.Context, domain.Branch, string) error {
			return errors.New("replay boom")
		}
		child, err := z.svc.ForkBranch(ctx, dbbranch.ForkBranchRequest{
			Source: name("x"), Name: name("c"), Checkpoint: "c1", ReplayNote: `{"v":1}`, CleanupOnFail: true,
		}, nil)
		if err == nil || !strings.Contains(err.Error(), "replay boom") {
			t.Fatalf("err = %v", err)
		}
		if child.Name != (domain.Name{}) {
			t.Errorf("child should be empty on cleanup: %+v", child)
		}
		if _, err := z.store.GetBranch(ctx, name("c")); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("child still in store: %v", err)
		}
		if ok, _ := z.sim.Exists(ctx, "tank/db-branch/branches/c"); ok {
			t.Error("child dataset still exists")
		}
		if z.server.running["branch-c"] {
			t.Error("child server still running")
		}
	})

	t.Run("InitSQLやsaveBranch失敗時もCleanupOnFailなら子を消す", func(t *testing.T) {
		z := newZEnv(t)
		z.history(t)
		z.server.failOn = "exec-as"
		child, err := z.svc.ForkBranch(ctx, dbbranch.ForkBranchRequest{
			Source: name("x"), Name: name("c"), Checkpoint: "c1", InitSQL: "BAD", CleanupOnFail: true,
		}, nil)
		if err == nil || child.Name != (domain.Name{}) {
			t.Fatalf("child=%+v err=%v", child, err)
		}
		if _, err := z.store.GetBranch(ctx, name("c")); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("child still in store: %v", err)
		}
		if ok, _ := z.sim.Exists(ctx, "tank/db-branch/branches/c"); ok {
			t.Error("child dataset still exists")
		}

		z2 := newZEnv(t)
		z2.history(t)
		z2.svc.Store = &failingStore{Store: z2.store, failOn: "put-branch-ready", err: errors.New("raft lost")}
		child2, err := z2.svc.ForkBranch(ctx, dbbranch.ForkBranchRequest{
			Source: name("x"), Name: name("c"), Checkpoint: "c1", CleanupOnFail: true,
		}, nil)
		if err == nil || child2.Name != (domain.Name{}) {
			t.Fatalf("saveBranch cleanup: child=%+v err=%v", child2, err)
		}
		if _, err := z2.store.GetBranch(ctx, name("c")); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("child still in store after saveBranch failure: %v", err)
		}
	})

	t.Run("CleanupOnFailで削除自体が失敗したらfailedとして残す", func(t *testing.T) {
		z := newZEnv(t)
		z.history(t)
		z.svc.AfterRestore = func(context.Context, domain.Branch, string) error {
			return errors.New("replay boom")
		}
		z.svc.Store = &failingStore{Store: z.store, deleteBranchErr: errors.New("delete failed")}
		child, err := z.svc.ForkBranch(ctx, dbbranch.ForkBranchRequest{
			Source: name("x"), Name: name("c"), Checkpoint: "c1", ReplayNote: `{"v":1}`, CleanupOnFail: true,
		}, nil)
		if err == nil || child.Name != name("c") {
			t.Fatalf("child=%+v err=%v", child, err)
		}
		if b, _ := z.store.GetBranch(ctx, name("c")); b.Status != domain.BranchFailed {
			t.Errorf("status = %s, want failed", b.Status)
		}
	})

	t.Run("replayForkBranchのStart失敗やAfterRestore未設定でも子を消す", func(t *testing.T) {
		noopAfter := func(context.Context, domain.Branch, string) error { return nil }
		z := newZEnv(t)
		z.history(t)
		z.svc.AfterRestore = noopAfter
		z.server.failOn = "start"
		child, err := z.svc.ForkBranch(ctx, dbbranch.ForkBranchRequest{
			Source: name("x"), Name: name("c"), Checkpoint: "c1", ReplayNote: `{"v":1}`, CleanupOnFail: true,
		}, nil)
		if err == nil || child.Name != (domain.Name{}) {
			t.Fatalf("start failure: child=%+v err=%v", child, err)
		}
		if _, err := z.store.GetBranch(ctx, name("c")); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("child still in store: %v", err)
		}

		z3 := newZEnv(t)
		z3.history(t)
		z3.svc.AfterRestore = noopAfter
		z3.server.failOn = "prepare"
		if _, err := z3.svc.ForkBranch(ctx, dbbranch.ForkBranchRequest{
			Source: name("x"), Name: name("c"), Checkpoint: "c1", ReplayNote: `{"v":1}`, CleanupOnFail: true,
		}, nil); err == nil {
			t.Fatal("want prepare error")
		}

		z4 := newZEnv(t)
		z4.history(t)
		z4.svc.AfterRestore = noopAfter
		z4.svc.ServerOptions = func(context.Context, domain.Branch, bool) ([]string, error) {
			return nil, errors.New("options failed")
		}
		if _, err := z4.svc.ForkBranch(ctx, dbbranch.ForkBranchRequest{
			Source: name("x"), Name: name("c"), Checkpoint: "c1", Record: true, ReplayNote: `{"v":1}`, CleanupOnFail: true,
		}, nil); err == nil {
			t.Fatal("want branchSpec error")
		}
	})
}
