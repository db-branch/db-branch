package dbbranch_test

import (
	"context"
	"strings"
	"testing"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/usecase/dbbranch"
)

type tunnelCleaningServer struct {
	historyServer
	swept []string
}

func (s *tunnelCleaningServer) DropUsersByPrefix(_ context.Context, srv domain.Server, prefix string, _ map[string]bool) error {
	s.swept = append(s.swept, srv.ID+":"+prefix)
	return nil
}

func TestBranchLifecycle_PauseResetDeleteとForkでトンネル失効とJITユーザー掃除を行う(t *testing.T) {
	z := newZEnv(t)
	ts := &tunnelCleaningServer{historyServer: historyServer{crashServer: crashServer{z.server, z.crash}}}
	z.svc.Servers = map[domain.Engine]domain.DBServer{domain.MySQL: ts}
	z.branch(t)

	var closed []string
	z.svc.OnCloseBranchTunnels = func(branchName, reason string) {
		closed = append(closed, branchName+":"+reason)
	}

	// Fork sweeps _t_* JIT users inherited from parent.
	if _, err := z.svc.ForkBranch(ctx, dbbranch.ForkBranchRequest{
		Source: name("x"), Name: name("x-fork"),
	}, nil); err != nil {
		t.Fatalf("ForkBranch: %v", err)
	}
	if !strings.Contains(strings.Join(ts.swept, ","), "branch-x-fork:_t_") {
		t.Fatalf("ForkBranch did not sweep _t_: %v", ts.swept)
	}

	// Pause, Reset, Delete invoke OnCloseBranchTunnels before changing branch state.
	if _, err := z.svc.PauseBranch(ctx, name("x"), nil); err != nil {
		t.Fatalf("PauseBranch: %v", err)
	}
	if _, err := z.svc.ResumeBranch(ctx, name("x"), nil); err != nil {
		t.Fatalf("ResumeBranch: %v", err)
	}
	if _, err := z.svc.ResetBranch(ctx, name("x"), nil); err != nil {
		t.Fatalf("ResetBranch: %v", err)
	}
	if err := z.svc.DeleteBranch(ctx, name("x-fork"), nil); err != nil {
		t.Fatalf("DeleteBranch(child): %v", err)
	}
	brX, err := z.svc.GetBranch(ctx, name("x"))
	if err != nil {
		t.Fatalf("GetBranch: %v", err)
	}
	if _, spec, err := z.svc.BranchServer(ctx, brX); err != nil || spec.ID != "branch-x" {
		t.Fatalf("BranchServer = (%+v, %v)", spec, err)
	}
	badBr := brX
	badBr.Runtime.Engine = "unknown"
	if _, _, err := z.svc.BranchServer(ctx, badBr); err == nil {
		t.Fatal("BranchServer(unknown engine) should fail")
	}
	if err := z.svc.DeleteBranch(ctx, name("x"), nil); err != nil {
		t.Fatalf("DeleteBranch(parent): %v", err)
	}

	got := strings.Join(closed, ",")
	for _, want := range []string{"x:branch_paused", "x:branch_reset", "x-fork:branch_deleted", "x:branch_deleted"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in closed callbacks: %v", want, closed)
		}
	}
	if !strings.Contains(strings.Join(ts.swept, ","), "branch-x:_t_") {
		t.Errorf("ResetBranch did not sweep _t_: %v", ts.swept)
	}
}
