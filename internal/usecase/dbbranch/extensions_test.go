package dbbranch_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/db-branch/db-branch/internal/domain"
)

type extInspectServer struct {
	*fakeServer
	exts     map[string][]string
	preloads map[string][]string
	err      error
}

func (s *extInspectServer) InstanceExtensions(_ context.Context, srv domain.Server) ([]string, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.exts[srv.ID], nil
}

func (s *extInspectServer) InstancePreloads(srv domain.Server) []string {
	return s.preloads[srv.ID]
}

func pgEnv(t *testing.T, pg18 domain.RuntimeRef) (*env, *extInspectServer) {
	t.Helper()
	e := newEnv(t)
	srv := &extInspectServer{
		fakeServer: e.server,
		exts:       map[string][]string{},
		preloads:   map[string][]string{},
	}
	e.svc.Servers[domain.Postgres] = srv
	e.svc.Runtimes = fakeRuntimes{installed: map[domain.RuntimeRef]bool{pg18: true, mysql84: true}}
	return e, srv
}

func TestExtensionInUse_自ノードのベースやブランチが使っていれば使用中(t *testing.T) {
	pg18 := domain.RuntimeRef{Engine: domain.Postgres, Version: "18.7"}
	e, srv := pgEnv(t, pg18)
	pgvector, _ := domain.LookupPGExtension("pgvector")
	pgcron, _ := domain.LookupPGExtension("pg_cron")

	// Empty state -> not in use.
	if used, err := e.svc.ExtensionInUse(ctx, pg18, pgvector); err != nil || used {
		t.Fatalf("empty = (%v, %v)", used, err)
	}
	// Another node's branch using vector -> does not block local runtime.
	_ = e.store.PutBranch(ctx, domain.Branch{Name: name("remote"), Node: "node2", Runtime: pg18})
	srv.exts["branch-remote"] = []string{"vector"}
	if used, err := e.svc.ExtensionInUse(ctx, pg18, pgvector); err != nil || used {
		t.Fatalf("remote branch = (%v, %v)", used, err)
	}

	// Own base using vector -> blocked.
	_ = e.storage.Create(ctx, "tank/db-branch/bases/app", nil)
	_ = e.store.PutBase(ctx, domain.Base{Name: name("app"), Node: "node1", Runtime: pg18, Status: domain.BaseReady})
	srv.exts["base-app"] = []string{"pg_trgm"}
	if used, err := e.svc.ExtensionInUse(ctx, pg18, pgvector); err != nil || used {
		t.Fatalf("unrelated ext = (%v, %v)", used, err)
	}
	srv.exts["base-app"] = []string{"vector"}
	if used, err := e.svc.ExtensionInUse(ctx, pg18, pgvector); err != nil || !used {
		t.Fatalf("own base with vector = (%v, %v)", used, err)
	}

	// Own branch using preload lib (even without SQL ext) -> blocked for pg_cron.
	srv.exts["base-app"] = nil
	_ = e.storage.Create(ctx, "tank/db-branch/branches/dev", nil)
	_ = e.store.PutBranch(ctx, domain.Branch{Name: name("dev"), Base: name("app"), Node: "node1", Runtime: pg18, Status: domain.BranchReady})
	srv.exts["branch-dev"] = []string{"pg_cron"}
	if used, err := e.svc.ExtensionInUse(ctx, pg18, pgcron); err != nil || !used {
		t.Fatalf("own branch with pg_cron = (%v, %v)", used, err)
	}

	// Inspector error propagates.
	srv.err = errors.New("psql failed")
	if _, err := e.svc.ExtensionInUse(ctx, pg18, pgcron); err == nil {
		t.Fatal("expected inspector error")
	}

	// Non-inspector engine returns false cleanly.
	if used, err := e.svc.ExtensionInUse(ctx, mysql84, pgvector); err != nil || used {
		t.Fatalf("mysql = (%v, %v)", used, err)
	}
	// Unknown engine returns false cleanly.
	if used, err := e.svc.ExtensionInUse(ctx, domain.RuntimeRef{Engine: "oracle", Version: "1"}, pgvector); err != nil || used {
		t.Fatalf("unknown engine = (%v, %v)", used, err)
	}
}

func TestRunningInstancesNeedingPreload_設定未反映の稼働中インスタンスを列挙する(t *testing.T) {
	pg18 := domain.RuntimeRef{Engine: domain.Postgres, Version: "18.7"}
	e, srv := pgEnv(t, pg18)

	if got := e.svc.RunningInstancesNeedingPreload(ctx, pg18, nil); len(got) != 0 {
		t.Fatalf("empty preloads = %v", got)
	}
	if got := e.svc.RunningInstancesNeedingPreload(ctx, domain.RuntimeRef{Engine: "oracle", Version: "1"}, []string{"pg_cron"}); len(got) != 0 {
		t.Fatalf("unknown engine = %v", got)
	}
	if got := e.svc.RunningInstancesNeedingPreload(ctx, mysql84, []string{"pg_cron"}); len(got) != 0 {
		t.Fatalf("non-inspector engine = %v", got)
	}

	// Running base without pg_cron in preloads -> needs restart.
	baseDS := "tank/db-branch/bases/app"
	_ = e.storage.Create(ctx, baseDS, nil)
	srv.preloads["base-app"] = []string{"pg_stat_statements"}
	_ = e.store.PutBase(ctx, domain.Base{Name: name("app"), Node: "node1", Runtime: pg18})
	e.server.running["base-app"] = true

	// Running branch already having pg_cron -> does NOT need restart.
	okDS := "tank/db-branch/branches/ok"
	_ = e.storage.Create(ctx, okDS, nil)
	srv.preloads["branch-ok"] = []string{"pg_stat_statements", "pg_cron"}
	_ = e.store.PutBranch(ctx, domain.Branch{Name: name("ok"), Base: name("app"), Node: "node1", Runtime: pg18})
	e.server.running["branch-ok"] = true

	// Running branch with no preloads configured yet -> needs restart.
	needDS := "tank/db-branch/branches/need"
	_ = e.storage.Create(ctx, needDS, nil)
	_ = e.store.PutBranch(ctx, domain.Branch{Name: name("need"), Base: name("app"), Node: "node1", Runtime: pg18})
	e.server.running["branch-need"] = true

	// Stopped branch -> does NOT need restart.
	stopDS := "tank/db-branch/branches/stopped"
	_ = e.storage.Create(ctx, stopDS, nil)
	_ = e.store.PutBranch(ctx, domain.Branch{Name: name("stopped"), Base: name("app"), Node: "node1", Runtime: pg18})

	got := e.svc.RunningInstancesNeedingPreload(ctx, pg18, []string{"pg_cron"})
	want := []string{"base:app", "branch:need"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("RunningInstancesNeedingPreload = %v, want %v", got, want)
	}

	// Missing datasets on storage are skipped cleanly.
	_ = e.store.PutBase(ctx, domain.Base{Name: name("ghostbase"), Node: "node1", Runtime: pg18})
	_ = e.store.PutBranch(ctx, domain.Branch{Name: name("ghostbr"), Base: name("app"), Node: "node1", Runtime: pg18})
	if got := e.svc.RunningInstancesNeedingPreload(ctx, pg18, []string{"pg_cron"}); !reflect.DeepEqual(got, want) {
		t.Fatalf("with ghost instances = %v, want %v", got, want)
	}

	// Store list failures return error in ExtensionInUse and nil in RunningInstancesNeedingPreload.
	pgvector, _ := domain.LookupPGExtension("pgvector")
	e.svc.Store = extListErrStore{Store: e.store, listBasesErr: errors.New("bases boom")}
	if _, err := e.svc.ExtensionInUse(ctx, pg18, pgvector); err == nil {
		t.Fatal("expected ListBases err")
	}
	if got := e.svc.RunningInstancesNeedingPreload(ctx, pg18, []string{"pg_cron"}); len(got) != 0 {
		t.Fatalf("ListBases err preload = %v", got)
	}
	e.svc.Store = extListErrStore{Store: e.store, listBranchesErr: errors.New("branches boom")}
	if _, err := e.svc.ExtensionInUse(ctx, pg18, pgvector); err == nil {
		t.Fatal("expected ListBranches err")
	}
}

type extListErrStore struct {
	domain.Store
	listBasesErr    error
	listBranchesErr error
}

func (s extListErrStore) ListBases(ctx context.Context) ([]domain.Base, error) {
	if s.listBasesErr != nil {
		return nil, s.listBasesErr
	}
	return s.Store.ListBases(ctx)
}

func (s extListErrStore) ListBranches(ctx context.Context) ([]domain.Branch, error) {
	if s.listBranchesErr != nil {
		return nil, s.listBranchesErr
	}
	return s.Store.ListBranches(ctx)
}
