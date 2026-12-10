package dbbranch_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/usecase/dbbranch"
)

func newPGRunningBranch(t *testing.T, brName string) *zenv {
	t.Helper()
	z := newZEnv(t)
	z.svc.Servers[domain.Postgres] = crashServer{z.server, z.crash}
	z.svc.Runtimes = fakeRuntimes{installed: map[domain.RuntimeRef]bool{mysql84: true, pg18: true}}
	if _, err := z.svc.CreateBase(ctx, dbbranch.CreateBaseRequest{Name: name("pgbase"), Runtime: pg18}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := z.svc.CreateBranch(ctx, dbbranch.CreateBranchRequest{Name: name(brName), Base: name("pgbase")}, nil); err != nil {
		t.Fatal(err)
	}
	z.j.entries = nil
	z.server.flushCalls = nil
	return z
}

func TestCreateCheckpoint_PostgreSQLはスナップショット直前にCHECKPOINTを実行しMySQLでは実行しない(t *testing.T) {
	z := newPGRunningBranch(t, "x")
	z.tick()
	if _, err := z.svc.CreateCheckpoint(ctx, name("x"), "c1"); err != nil {
		t.Fatal(err)
	}
	flushAt := z.at("checkpoint-flush branch-x")
	snapAt := z.at("zfs snapshot " + live + "@ckpt-c1")
	if flushAt < 0 || snapAt < 0 || flushAt > snapAt {
		t.Fatalf("want checkpoint-flush before zfs snapshot, got %q", z.j.entries)
	}
	if len(z.server.flushCalls) != 1 || z.server.flushCalls[0].ID != "branch-x" || z.server.flushCalls[0].Port == 0 {
		t.Errorf("flushCalls = %+v", z.server.flushCalls)
	}

	// MySQL must not call FlushCheckpoint.
	zm := newZEnv(t)
	zm.branch(t)
	zm.checkpoint(t, "c1")
	if len(zm.server.flushCalls) != 0 || zm.at("checkpoint-flush") >= 0 {
		t.Errorf("MySQL must not flush CHECKPOINT: calls=%+v journal=%q", zm.server.flushCalls, zm.j.entries)
	}
}

func TestCreateCheckpoint_PostgreSQLのCHECKPOINTが失敗やタイムアウトしても警告ログを出してスナップショットを保存する(t *testing.T) {
	t.Run("接続失敗や権限エラー", func(t *testing.T) {
		z := newPGRunningBranch(t, "x")
		var logged []string
		z.svc.Logf = func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }
		z.server.flushErr = errors.New("permission denied for checkpoint")

		z.tick()
		c, err := z.svc.CreateCheckpoint(ctx, name("x"), "c1")
		if err != nil {
			t.Fatalf("CreateCheckpoint must succeed on flush error, got %v", err)
		}
		if c.Name != "c1" || z.at("zfs snapshot "+live+"@ckpt-c1") < 0 {
			t.Errorf("snapshot not taken: checkpoint=%+v journal=%q", c, z.j.entries)
		}
		if len(logged) == 0 || !strings.Contains(logged[0], "permission denied") {
			t.Errorf("expected warning log, got %q", logged)
		}
	})

	t.Run("タイムアウト", func(t *testing.T) {
		z := newPGRunningBranch(t, "x")
		z.svc.CheckpointFlushTimeout = 20 * time.Millisecond
		z.server.flushBlock = true
		var logged []string
		z.svc.Logf = func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }

		caller, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		start := time.Now()
		z.tick()
		c, err := z.svc.CreateCheckpoint(caller, name("x"), "c1")
		if err != nil {
			t.Fatalf("CreateCheckpoint must succeed on flush timeout, got %v", err)
		}
		if time.Since(start) > time.Second {
			t.Errorf("took %s, expected ~20ms timeout", time.Since(start))
		}
		if c.Name != "c1" || z.at("zfs snapshot "+live+"@ckpt-c1") < 0 {
			t.Errorf("snapshot not taken: %q", z.j.entries)
		}
		if len(logged) == 0 || !strings.Contains(logged[0], context.DeadlineExceeded.Error()) {
			t.Errorf("expected deadline warning log, got %q", logged)
		}
	})

	t.Run("LiveCheckpointer未実装やspec取得失敗でもスナップショットは続行する", func(t *testing.T) {
		z := newPGRunningBranch(t, "x")
		// Wrap fakeServer as plain domain.DBServer without LiveCheckpointer.
		type plainDBServer struct{ domain.DBServer }
		z.svc.Servers[domain.Postgres] = plainDBServer{z.server}
		z.tick()
		if _, err := z.svc.CreateCheckpoint(ctx, name("x"), "c1"); err != nil {
			t.Fatalf("CreateCheckpoint without LiveCheckpointer = %v", err)
		}

		// Storage.Info failure in spec() logs warning and still proceeds to snapshot.
		z2 := newPGRunningBranch(t, "x")
		var logged []string
		z2.svc.Logf = func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }
		z2.sim.readFail = "Info"
		z2.tick()
		if _, err := z2.svc.CreateCheckpoint(ctx, name("x"), "c2"); err != nil {
			t.Fatalf("CreateCheckpoint with spec Info error = %v", err)
		}
		if len(logged) == 0 || !strings.Contains(logged[0], "skipping pre-checkpoint CHECKPOINT") {
			t.Errorf("expected skipping warning log, got %q", logged)
		}
	})
}

func TestForkBranch_PostgreSQLのライブフォークはスナップショット直前にCHECKPOINTを実行しクリーンや停止中では実行しない(t *testing.T) {
	t.Run("稼働中のライブフォーク", func(t *testing.T) {
		z := newPGRunningBranch(t, "x")
		if _, err := z.svc.ForkBranch(ctx, dbbranch.ForkBranchRequest{Source: name("x"), Name: name("y")}, nil); err != nil {
			t.Fatal(err)
		}
		flushAt := z.at("checkpoint-flush branch-x")
		snapAt := z.at("zfs snapshot " + live + "@fork-y")
		if flushAt < 0 || snapAt < 0 || flushAt > snapAt {
			t.Fatalf("want checkpoint-flush before fork snapshot, got %q", z.j.entries)
		}
	})

	t.Run("ライブフォークでCHECKPOINTが失敗しても続行する", func(t *testing.T) {
		z := newPGRunningBranch(t, "x")
		var logged []string
		z.svc.Logf = func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }
		z.server.flushErr = errors.New("connect failed")
		if _, err := z.svc.ForkBranch(ctx, dbbranch.ForkBranchRequest{Source: name("x"), Name: name("y")}, nil); err != nil {
			t.Fatalf("live fork must continue on flush error: %v", err)
		}
		if len(logged) == 0 || !strings.Contains(logged[0], "connect failed") {
			t.Errorf("expected warning log, got %q", logged)
		}
	})

	t.Run("クリーンフォークは停止後にスナップショットするため呼ばない", func(t *testing.T) {
		z := newPGRunningBranch(t, "x")
		if _, err := z.svc.ForkBranch(ctx, dbbranch.ForkBranchRequest{Source: name("x"), Name: name("y"), Clean: true}, nil); err != nil {
			t.Fatal(err)
		}
		if len(z.server.flushCalls) != 0 {
			t.Errorf("clean fork must not call FlushCheckpoint: %+v", z.server.flushCalls)
		}
	})

	t.Run("停止中ブランチのフォークは呼ばない", func(t *testing.T) {
		z := newPGRunningBranch(t, "x")
		if _, err := z.svc.PauseBranch(ctx, name("x"), nil); err != nil {
			t.Fatal(err)
		}
		z.server.flushCalls = nil
		if _, err := z.svc.ForkBranch(ctx, dbbranch.ForkBranchRequest{Source: name("x"), Name: name("y")}, nil); err != nil {
			t.Fatal(err)
		}
		if len(z.server.flushCalls) != 0 {
			t.Errorf("paused fork must not call FlushCheckpoint: %+v", z.server.flushCalls)
		}
	})

	t.Run("チェックポイント指定フォークは既存スナップショットを使うため呼ばない", func(t *testing.T) {
		z := newPGRunningBranch(t, "x")
		z.checkpoint(t, "cp1")
		z.server.flushCalls = nil
		if _, err := z.svc.ForkBranch(ctx, dbbranch.ForkBranchRequest{Source: name("x"), Name: name("y"), Checkpoint: "cp1"}, nil); err != nil {
			t.Fatal(err)
		}
		if len(z.server.flushCalls) != 0 {
			t.Errorf("checkpoint fork must not call FlushCheckpoint: %+v", z.server.flushCalls)
		}
	})
}

func TestMergeBranch_PostgreSQLのdry_run稼働中のみスナップショット直前にCHECKPOINTを実行する(t *testing.T) {
	setup := func(t *testing.T) *zenv {
		t.Helper()
		z := newPGRunningBranch(t, "x")
		z.svc.Merger = &fakeMerger{diffPlan: domain.MergePlan{Inserted: 1}}
		z.checkpoint(t, "cp1")
		z.sim.write(live, "line0")
		z.checkpoint(t, "cp2")
		z.restore(t, "cp1")
		z.sim.write(live, "line1")
		z.j.entries = nil
		z.server.flushCalls = nil
		return z
	}

	// DryRun while BranchReady -> live snapshot taken without stopping server -> FlushCheckpoint runs before snapshot.
	z := setup(t)
	if _, err := z.svc.MergeBranch(ctx, dbbranch.MergeBranchRequest{Name: name("x"), SourceLine: intPtr(0), DryRun: true}, nil); err != nil {
		t.Fatal(err)
	}
	flushAt := z.at("checkpoint-flush branch-x")
	snapAt := z.at("zfs snapshot " + live + "@merge-live-")
	if flushAt < 0 || snapAt < 0 || flushAt > snapAt {
		t.Fatalf("dry-run ready merge must flush before live snapshot: %q", z.j.entries)
	}

	// Non-DryRun stops server cleanly before live snapshot -> FlushCheckpoint must not run.
	z2 := setup(t)
	if _, err := z2.svc.MergeBranch(ctx, dbbranch.MergeBranchRequest{Name: name("x"), SourceLine: intPtr(0)}, nil); err != nil {
		t.Fatal(err)
	}
	if len(z2.server.flushCalls) != 0 {
		t.Errorf("non-dry-run merge stops server before snapshot, must not call FlushCheckpoint: %+v", z2.server.flushCalls)
	}
}

func TestUpgradeBranch_PostgreSQLは停止後に自動チェックポイントを取るためCHECKPOINTを呼ばない(t *testing.T) {
	z := newPGRunningBranch(t, "x")
	z.svc.Runtimes = fakeRuntimes{installed: map[domain.RuntimeRef]bool{pg18: true, pg19: true}}
	z.server.plan = domain.UpgradePlan{}
	if _, err := z.svc.UpgradeBranch(ctx, dbbranch.UpgradeRequest{Name: name("x"), To: pg19}, nil); err != nil {
		t.Fatal(err)
	}
	if len(z.server.flushCalls) != 0 {
		t.Errorf("upgrade stops server before before-upgrade snapshot, must not call FlushCheckpoint: %+v", z.server.flushCalls)
	}
}
