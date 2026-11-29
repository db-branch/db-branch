package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/filestore"
	"github.com/db-branch/db-branch/internal/usecase/operation"
)

func TestWireUpdates_単一ノードでも稼働中モジュールと問題を報告し更新を完了できる(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	prevVersion := version
	version = "0.4.3"
	t.Cleanup(func() { version = prevVersion })

	// wireUpdates starts a supervision loop that writes the state until ctx is
	// cancelled; t.TempDir's cleanup could race a write still in flight. Stop
	// the loop first and retry the removal briefly.
	dir, err := os.MkdirTemp("", "wireupdates-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		for i := 0; i < 50; i++ {
			if os.RemoveAll(dir) == nil {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	})
	st := &filestore.Store{Path: filepath.Join(dir, "state.json")}
	now := time.Now().UTC()
	if err := st.PutModule(ctx, domain.ModuleSpec{Name: "proxysql", Version: "0.4.1", Wanted: true}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutUpdateCheck(ctx, domain.UpdateCheck{
		At: now,
		By: "n1",
		Packages: map[string][]domain.PackageVersion{
			"db-branch":          {{Version: "0.4.3"}},
			"db-branch-proxysql": {{Version: "0.4.3"}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	r := domain.NewRollout("r1", "0.4.3", []string{"n1"}, map[string]string{"n1": "0.4.2"}, now)
	r.Modules = map[string]string{"db-branch-proxysql": "0.4.3"}
	if err := st.StartRollout(ctx, r); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordRollout(ctx, domain.RolloutEvent{Rollout: "r1", Node: "n1", State: domain.NodeUpdating, At: now}); err != nil {
		t.Fatal(err)
	}

	bus := operation.NewBus(8)
	mods := func() []string { return []string{"proxysql 0.4.3"} }
	probs := func() map[string]string { return map[string]string{"audit": "start timed out"} }

	upd := wireUpdates(ctx, st, nil, "n1", mods, probs, bus, discardLog())
	if upd == nil {
		t.Fatal("wireUpdates returned nil")
	}

	nodes, err := upd.Nodes(ctx)
	if err != nil || len(nodes) != 1 {
		t.Fatalf("Nodes = %+v, %v", nodes, err)
	}
	if len(nodes[0].Modules) != 1 || nodes[0].Modules[0] != "proxysql 0.4.3" {
		t.Errorf("node modules = %v, want [proxysql 0.4.3]", nodes[0].Modules)
	}
	if nodes[0].ModuleProblems["audit"] != "start timed out" {
		t.Errorf("node module problems = %v, want audit problem", nodes[0].ModuleProblems)
	}

	v, err := upd.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Nodes) != 1 || v.Nodes[0].Modules["proxysql"] != "0.4.3" {
		t.Errorf("view nodes = %+v", v.Nodes)
	}

	// wireUpdates also runs its own supervision loop, which may tick first:
	// then a Tick here answers ErrConflict ("the rollout is done"), or the node
	// is done one tick before the rollout. Tick until the rollout settles.
	var gotR domain.Rollout
	deadline := time.Now().Add(5 * time.Second)
	for {
		if err := upd.Tick(ctx); err != nil && !errors.Is(err, domain.ErrConflict) {
			t.Fatalf("Tick: %v", err)
		}
		var err error
		if gotR, err = st.GetRollout(ctx); err != nil {
			t.Fatal(err)
		}
		if gotR.Status == domain.RolloutDone || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if gotR.Status != domain.RolloutDone || gotR.Nodes["n1"].State != domain.NodeDone {
		t.Errorf("rollout = %+v, want done", gotR)
	}
}
