package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/config"
	"github.com/db-branch/db-branch/internal/interface/httpapi"
	"github.com/db-branch/db-branch/internal/usecase/tunnel"
	"github.com/db-branch/db-branch/pkg/ext"
)

type fakeTunnelStorage struct {
	mount string
}

func (f fakeTunnelStorage) Create(context.Context, string, map[string]string) error { return nil }
func (f fakeTunnelStorage) Snapshot(context.Context, domain.Snapshot) error          { return nil }
func (f fakeTunnelStorage) Clone(context.Context, domain.Snapshot, string) error     { return nil }
func (f fakeTunnelStorage) Rollback(context.Context, domain.Snapshot) error          { return nil }
func (f fakeTunnelStorage) Destroy(context.Context, string) error                    { return nil }
func (f fakeTunnelStorage) DestroySnapshot(context.Context, domain.Snapshot) error   { return nil }
func (f fakeTunnelStorage) Exists(context.Context, string) (bool, error)             { return true, nil }
func (f fakeTunnelStorage) Info(context.Context, string) (domain.DatasetInfo, error) {
	return domain.DatasetInfo{Mountpoint: f.mount}, nil
}

type baseFakeDB struct {
	created []string
	err     error
}

func (f *baseFakeDB) Initialize(context.Context, domain.Server) error      { return nil }
func (f *baseFakeDB) PrepareClone(context.Context, domain.Server) error    { return nil }
func (f *baseFakeDB) Start(context.Context, domain.Server) error           { return nil }
func (f *baseFakeDB) Stop(context.Context, domain.Server, domain.StopMode) error {
	return nil
}
func (f *baseFakeDB) Running(context.Context, domain.Server) (bool, error) { return true, nil }
func (f *baseFakeDB) Exec(context.Context, domain.Server, string) error    { return nil }
func (f *baseFakeDB) ExecAs(context.Context, domain.Server, string, string, string) error {
	return nil
}
func (f *baseFakeDB) CreateUser(_ context.Context, _ domain.Server, user, _ string) error {
	f.created = append(f.created, "base:"+user)
	return f.err
}
func (f *baseFakeDB) Load(context.Context, domain.Server, string) error { return nil }
func (f *baseFakeDB) Remove(context.Context, domain.Server) error       { return nil }
func (f *baseFakeDB) Admin(s domain.Server) domain.AdminAccess          { return domain.AdminAccess{Port: s.Port} }

type cloneOnlyDB struct {
	baseFakeDB
	dropped []string
}

func (f *cloneOnlyDB) DropUser(_ context.Context, _ domain.Server, user string) error {
	f.dropped = append(f.dropped, "clone:"+user)
	return nil
}

type mysqlFakeDB struct {
	baseFakeDB
	calls []string
}

func (f *mysqlFakeDB) CreateUserForHost(_ context.Context, _ domain.Server, user, _, host string) error {
	f.calls = append(f.calls, "create:"+user+"@"+host)
	return nil
}
func (f *mysqlFakeDB) KillUser(_ context.Context, _ domain.Server, user string) error {
	f.calls = append(f.calls, "kill:"+user)
	return nil
}
func (f *mysqlFakeDB) DropUserForHost(_ context.Context, _ domain.Server, user, host string) error {
	f.calls = append(f.calls, "drop:"+user+"@"+host)
	return nil
}
func (f *mysqlFakeDB) DropUsersByPrefix(_ context.Context, _ domain.Server, prefix string, _ map[string]bool) error {
	f.calls = append(f.calls, "sweep:"+prefix)
	return f.err
}

type pgFakeDB struct {
	baseFakeDB
	calls []string
}

func (f *pgFakeDB) CreateTunnelUser(_ context.Context, _ domain.Server, user, _ string, _ time.Time) error {
	f.calls = append(f.calls, "create:"+user)
	return nil
}
func (f *pgFakeDB) TerminateUser(_ context.Context, _ domain.Server, user string) error {
	f.calls = append(f.calls, "term:"+user)
	return nil
}
func (f *pgFakeDB) DropUser(_ context.Context, _ domain.Server, user string) error {
	f.calls = append(f.calls, "drop:"+user)
	return nil
}
func (f *pgFakeDB) DropUsersByPrefix(_ context.Context, _ domain.Server, prefix string, _ map[string]bool) error {
	f.calls = append(f.calls, "sweep:"+prefix)
	return f.err
}

type tunnelAuditRecorder struct {
	events []ext.Event
	err    error
}

func (r *tunnelAuditRecorder) Record(_ context.Context, e ext.Event) error {
	r.events = append(r.events, e)
	return r.err
}

func newAppForTunnelTest(t *testing.T, pool string) *App {
	t.Helper()
	c := config.Default()
	c.DataDir = t.TempDir()
	c.Pool = pool
	a, err := New(c)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

func TestDBTunnelProvisioner_AllEngines(t *testing.T) {
	ctx := context.Background()
	brName, _ := domain.ParseName("b1")
	baseName, _ := domain.ParseName("base1")
	br := domain.Branch{
		Name:    brName,
		Base:    baseName,
		Port:    40001,
		Runtime: domain.RuntimeRef{Engine: domain.MySQL, Version: "8.4.14"},
		Status:  domain.BranchReady,
	}

	// Nil or error getSvc propagates error.
	if err := (dbTunnelProvisioner{}).CreateJITUser(ctx, br, "127.0.0.1", "_t_1", "pw", time.Now()); !errors.Is(err, ErrNotInitialized) {
		t.Fatalf("nil getSvc err = %v, want ErrNotInitialized", err)
	}
	aUninitialized := newAppForTunnelTest(t, "")
	provErr := dbTunnelProvisioner{getSvc: aUninitialized.Branches}
	if err := provErr.KillUser(ctx, br, "_t_1"); !errors.Is(err, ErrNotInitialized) {
		t.Fatalf("uninitialized KillUser err = %v", err)
	}
	if err := provErr.DropJITUser(ctx, br, "127.0.0.1", "_t_1"); !errors.Is(err, ErrNotInitialized) {
		t.Fatalf("uninitialized DropJITUser err = %v", err)
	}
	if err := provErr.SweepJITUsers(ctx, br, "_t_", nil); !errors.Is(err, ErrNotInitialized) {
		t.Fatalf("uninitialized SweepJITUsers err = %v", err)
	}

	a := newAppForTunnelTest(t, "tank")
	svc, err := a.Branches()
	if err != nil {
		t.Fatal(err)
	}
	svc.Storage = fakeTunnelStorage{mount: t.TempDir()}
	prov := dbTunnelProvisioner{getSvc: a.Branches}

	// MySQL provisioner path.
	my := &mysqlFakeDB{}
	svc.Servers[domain.MySQL] = my
	exp := time.Now().Add(time.Hour)
	for _, call := range []error{
		prov.CreateJITUser(ctx, br, "127.0.0.1", "_t_my", "pw", exp),
		prov.KillUser(ctx, br, "_t_my"),
		prov.DropJITUser(ctx, br, "127.0.0.1", "_t_my"),
		prov.SweepJITUsers(ctx, br, "_t_", map[string]bool{}),
	} {
		if call != nil {
			t.Fatalf("mysql prov err = %v", call)
		}
	}
	if len(my.calls) != 4 || my.calls[0] != "create:_t_my@127.0.0.1" || my.calls[1] != "kill:_t_my" || my.calls[2] != "drop:_t_my@127.0.0.1" || my.calls[3] != "sweep:_t_" {
		t.Fatalf("mysql calls = %v", my.calls)
	}

	// PostgreSQL provisioner path.
	pg := &pgFakeDB{}
	svc.Servers[domain.Postgres] = pg
	br.Runtime = domain.RuntimeRef{Engine: domain.Postgres, Version: "16"}
	for _, call := range []error{
		prov.CreateJITUser(ctx, br, "127.0.0.1", "_t_pg", "pw", exp),
		prov.KillUser(ctx, br, "_t_pg"),
		prov.DropJITUser(ctx, br, "127.0.0.1", "_t_pg"),
		prov.SweepJITUsers(ctx, br, "_t_", map[string]bool{}),
	} {
		if call != nil {
			t.Fatalf("pg prov err = %v", call)
		}
	}
	if len(pg.calls) != 4 || pg.calls[0] != "create:_t_pg" || pg.calls[1] != "term:_t_pg" || pg.calls[2] != "drop:_t_pg" || pg.calls[3] != "sweep:_t_" {
		t.Fatalf("pg calls = %v", pg.calls)
	}

	// Generic fallback paths (CloneUserCleaner & plain DBServer).
	clone := &cloneOnlyDB{}
	svc.Servers[domain.MariaDB] = clone
	br.Runtime = domain.RuntimeRef{Engine: domain.MariaDB, Version: "11.4"}
	if err := prov.CreateJITUser(ctx, br, "127.0.0.1", "_t_cl", "pw", exp); err != nil {
		t.Fatal(err)
	}
	if err := prov.KillUser(ctx, br, "_t_cl"); err != nil {
		t.Fatal(err)
	}
	if err := prov.DropJITUser(ctx, br, "127.0.0.1", "_t_cl"); err != nil {
		t.Fatal(err)
	}
	if err := prov.SweepJITUsers(ctx, br, "_t_", nil); err != nil {
		t.Fatal(err)
	}
	if len(clone.created) != 1 || len(clone.dropped) != 1 {
		t.Fatalf("clone calls = %v / %v", clone.created, clone.dropped)
	}
	svc.Servers[domain.MariaDB] = &baseFakeDB{}
	if err := prov.DropJITUser(ctx, br, "127.0.0.1", "_t_plain"); err != nil {
		t.Fatal(err)
	}
}

func TestSweepBranchTunnels_AndLifecycle(t *testing.T) {
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	// Nil guards and uninitialized app.
	sweepBranchTunnels(ctx, nil, nil, "n1", log)
	tcfg := tunnel.DefaultConfig()
	tm := tunnel.NewManager(tcfg)
	sweepBranchTunnels(ctx, newAppForTunnelTest(t, ""), tm, "n1", log)

	a := newAppForTunnelTest(t, "tank")
	svc, err := a.Branches()
	if err != nil {
		t.Fatal(err)
	}
	svc.Storage = fakeTunnelStorage{mount: t.TempDir()}
	my := &mysqlFakeDB{}
	svc.Servers[domain.MySQL] = my
	tcfg.Provisioner = dbTunnelProvisioner{getSvc: a.Branches}
	tm.SetConfig(tcfg)

	baseName, _ := domain.ParseName("base1")
	nReady, _ := domain.ParseName("ready-here")
	nPaused, _ := domain.ParseName("paused-here")
	nRemote, _ := domain.ParseName("ready-remote")
	for _, b := range []domain.Branch{
		{Name: nReady, Base: baseName, Runtime: domain.RuntimeRef{Engine: domain.MySQL, Version: "8.4.14"}, Status: domain.BranchReady, Node: "n1"},
		{Name: nPaused, Base: baseName, Runtime: domain.RuntimeRef{Engine: domain.MySQL, Version: "8.4.14"}, Status: domain.BranchPaused, Node: "n1"},
		{Name: nRemote, Base: baseName, Runtime: domain.RuntimeRef{Engine: domain.MySQL, Version: "8.4.14"}, Status: domain.BranchReady, Node: "n2"},
	} {
		if err := svc.Store.PutBranch(ctx, b); err != nil {
			t.Fatal(err)
		}
	}

	sweepBranchTunnels(ctx, a, tm, "n1", log)
	if len(my.calls) != 1 || my.calls[0] != "sweep:_t_" {
		t.Fatalf("expected only ready local branch swept, got %v", my.calls)
	}

	my.err = errors.New("boom")
	sweepBranchTunnels(ctx, a, tm, "n1", log)

	// Reap loop exits cleanly on nil or cancelled ctx.
	tunnelReapLoop(ctx, nil)
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	tunnelReapLoop(cctx, tm)
}

func TestEmitTunnelAudit_MetaAndErrors(t *testing.T) {
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	rec := &tunnelAuditRecorder{}
	srv := &httpapi.Server{
		Node: "n1",
		Ext:  ext.Module{AuditSink: rec},
	}

	ev := tunnel.AuditEvent{
		Action:     "tunnel.close",
		Principal:  ext.Principal{ID: "user:alice@x.io", Name: "alice"},
		Branch:     "dev-1",
		TunnelID:   "tun_1",
		JITUser:    "_t_abc123",
		Node:       "n1",
		Remote:     "203.0.113.5",
		DurationMS: 4200,
		BytesTX:    128,
		BytesRX:    256,
		Reason:     "idle_timeout",
	}
	emitTunnelAudit(ctx, srv, log, ev)
	if len(rec.events) != 1 {
		t.Fatalf("events = %d, want 1", len(rec.events))
	}
	got := rec.events[0]
	if got.Action != "tunnel.close" || got.Node != "n1" || got.Resource.Kind != "branch" || got.Resource.Name != "dev-1" || got.Remote != "203.0.113.5" {
		t.Fatalf("unexpected event: %+v", got)
	}
	if got.Meta["tunnel_id"] != "tun_1" || got.Meta["jit_user"] != "_t_abc123" || got.Meta["bytes_tx"] != "128" || got.Meta["bytes_rx"] != "256" || got.Meta["duration_ms"] != "4200" || got.Meta["reason"] != "idle_timeout" {
		t.Fatalf("unexpected meta: %+v", got.Meta)
	}

	rec.err = errors.New("sink failed")
	emitTunnelAudit(ctx, srv, log, ev)
}
