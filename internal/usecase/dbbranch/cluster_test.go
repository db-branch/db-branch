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

type fakeNodes struct {
	nodes []domain.Node
	err   error
}

func (f *fakeNodes) PutNode(context.Context, domain.Node) error { return nil }
func (f *fakeNodes) DeleteNode(context.Context, string) error   { return nil }
func (f *fakeNodes) ListNodes(context.Context) ([]domain.Node, error) {
	return f.nodes, f.err
}

// clustered makes the env one node ("node1") of a cluster with node2 and node3.
func (e *env) clustered() *fakeNodes {
	n := &fakeNodes{}
	for _, name := range []string{"node1", "node2", "node3"} {
		n.nodes = append(n.nodes, domain.Node{Name: name, LastSeen: e.now, MemoryMB: 8192})
	}
	e.svc.Nodes = n
	e.svc.DownAfter = 30 * time.Second
	return n
}

func TestCreateBase_作ったノードを担当として記録する(t *testing.T) {
	e := newEnv(t)
	b := e.withBase(t)
	if b.Node != "node1" {
		t.Errorf("node = %q", b.Node)
	}
	if got, _ := e.store.GetBase(ctx, b.Name); got.Node != "node1" {
		t.Errorf("stored node = %q", got.Node)
	}
}

func TestCreateBranch_ベースを持つノードに置き担当として記録する(t *testing.T) {
	e := newEnv(t)
	e.clustered()
	e.withBase(t)
	node, err := e.svc.PlaceBranch(ctx, dbbranch.CreateBranchRequest{Name: name("x"), Base: name("prod")})
	if err != nil || node != "node1" {
		t.Fatalf("PlaceBranch = %q, %v", node, err)
	}
	b := e.withBranch(t, "x")
	if b.Node != "node1" {
		t.Errorf("node = %q", b.Node)
	}
}

func TestPlaceBranch_ベースのノードが止まっていれば置けない(t *testing.T) {
	e := newEnv(t)
	nodes := e.clustered()
	e.withBase(t)
	nodes.nodes[0].LastSeen = e.now.Add(-time.Minute)
	if _, err := e.svc.PlaceBranch(ctx, dbbranch.CreateBranchRequest{Name: name("x"), Base: name("prod")}); !errors.Is(err, domain.ErrNoCapacity) {
		t.Errorf("err = %v", err)
	}
	nodes.err = errors.New("raft down")
	if _, err := e.svc.PlaceBranch(ctx, dbbranch.CreateBranchRequest{Name: name("x"), Base: name("prod")}); err == nil {
		t.Error("node list failure: want error")
	}
}

func TestPlaceBranch_メモリ予算を超えるなら置けない(t *testing.T) {
	e := newEnv(t)
	nodes := e.clustered()
	e.withBase(t)
	// (128MB + overhead) per branch; a 300MB node (225MB budget) fits none.
	nodes.nodes[0].MemoryMB = 300
	if _, err := e.svc.PlaceBranch(ctx, dbbranch.CreateBranchRequest{Name: name("x"), Base: name("prod")}); !errors.Is(err, domain.ErrNoCapacity) {
		t.Errorf("err = %v", err)
	}
}

func TestPlaceBranch_ノードが報告したARC上限をメモリ予算から引く(t *testing.T) {
	e := newEnv(t)
	nodes := e.clustered()
	e.withBase(t)
	req := dbbranch.CreateBranchRequest{Name: name("x"), Base: name("prod")}
	// A 1000MB node has 750MB for branches by MemoryShare: one of (128MB + overhead) fits.
	nodes.nodes[0].MemoryMB = 1000
	if _, err := e.svc.PlaceBranch(ctx, req); err != nil {
		t.Fatalf("without a reported cap: %v", err)
	}
	nodes.nodes[0].ArcMaxMB = 900 // raised ARC: 100MB left, not enough for one
	if _, err := e.svc.PlaceBranch(ctx, req); !errors.Is(err, domain.ErrNoCapacity) {
		t.Errorf("raised ARC cap: err = %v", err)
	}
}

func TestPlaceBranch_存在しないベースやスナップショットは先に断る(t *testing.T) {
	e := newEnv(t)
	if _, err := e.svc.PlaceBranch(ctx, dbbranch.CreateBranchRequest{Name: name("x"), Base: name("nope")}); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("missing base: %v", err)
	}
	e.withBase(t)
	if _, err := e.svc.PlaceBranch(ctx, dbbranch.CreateBranchRequest{Name: name("x"), Base: name("prod"), Snapshot: "s-nope"}); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("missing snapshot: %v", err)
	}
}

func TestCreateBranch_他のノードを指定されたら自分では作らない(t *testing.T) {
	e := newEnv(t)
	e.clustered()
	e.withBase(t)
	_, err := e.svc.CreateBranch(ctx, dbbranch.CreateBranchRequest{Name: name("x"), Base: name("prod"), Node: "node2"}, nil)
	if !errors.Is(err, domain.ErrNoCapacity) {
		t.Errorf("err = %v (node2 lacks the snapshot)", err)
	}
	if _, err := e.store.GetBranch(ctx, name("x")); !errors.Is(err, domain.ErrNotFound) {
		t.Error("nothing should be reserved")
	}
}

func TestCreateBranch_ポートはノードごとに割り当てる(t *testing.T) {
	e := newEnv(t)
	e.withBase(t) // port 40000 on node1
	_ = e.store.PutBranch(ctx, domain.Branch{Name: name("remote"), Node: "node2", Port: 40001})
	b := e.withBranch(t, "x")
	if b.Port != 40001 {
		t.Errorf("port = %d, want 40001 (40001 on node2 does not collide)", b.Port)
	}
}

func Test他のノードが担当するものは操作しない(t *testing.T) {
	e := newEnv(t)
	e.withBase(t)
	_ = e.store.PutBranch(ctx, domain.Branch{Name: name("remote"), Base: name("prod"), Node: "node2", Status: domain.BranchReady, Runtime: mysql84})
	_ = e.store.PutBase(ctx, domain.Base{Name: name("far"), Node: "node2", Status: domain.BaseReady, Runtime: mysql84})
	checks := map[string]error{
		"reset":         func() error { _, err := e.svc.ResetBranch(ctx, name("remote"), nil); return err }(),
		"delete":        e.svc.DeleteBranch(ctx, name("remote"), nil),
		"snapshot base": func() error { _, err := e.svc.SnapshotBase(ctx, name("far"), nil); return err }(),
		"start base":    e.svc.StartBase(ctx, name("far")),
		"stop base":     e.svc.StopBase(ctx, name("far")),
		"delete base":   e.svc.DeleteBase(ctx, name("far")),
	}
	for what, err := range checks {
		if !errors.Is(err, dbbranch.ErrOtherNode) {
			t.Errorf("%s: %v", what, err)
		}
	}
	if b, _ := e.store.GetBranch(ctx, name("remote")); b.Status != domain.BranchReady {
		t.Errorf("remote branch touched: %+v", b)
	}
	if len(e.j.entries) != 0 {
		t.Errorf("did work: %v", e.j.entries)
	}
}

func TestExpireとRecover_自分が担当するブランチだけを扱う(t *testing.T) {
	e := newEnv(t)
	e.withBase(t)
	past := e.now.Add(-time.Hour)
	_ = e.store.PutBranch(ctx, domain.Branch{Name: name("remote"), Base: name("prod"), Node: "node2", Status: domain.BranchReady, Runtime: mysql84, ExpiresAt: &past})
	_ = e.store.PutBranch(ctx, domain.Branch{Name: name("remote-new"), Base: name("prod"), Node: "node2", Status: domain.BranchProvisioning, Runtime: mysql84})
	if deleted, err := e.svc.Expire(ctx); err != nil || len(deleted) != 0 {
		t.Errorf("Expire = %v, %v", deleted, err)
	}
	if err := e.svc.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if b, _ := e.store.GetBranch(ctx, name("remote-new")); b.Status != domain.BranchProvisioning {
		t.Errorf("another node's create was marked: %+v", b)
	}
	if len(e.j.entries) != 0 {
		t.Errorf("did work: %v", e.j.entries)
	}
}

func TestAdopt_担当のない記録はデータセットを持つノードが引き取る(t *testing.T) {
	e := newEnv(t)
	e.withBase(t)
	e.withBranch(t, "here")
	// Records written before nodes were tracked.
	for _, n := range []string{"here"} {
		b, _ := e.store.GetBranch(ctx, name(n))
		b.Node = ""
		_ = e.store.PutBranch(ctx, b)
	}
	base, _ := e.store.GetBase(ctx, name("prod"))
	base.Node = ""
	_ = e.store.PutBase(ctx, base)
	_ = e.store.PutBranch(ctx, domain.Branch{Name: name("elsewhere"), Base: name("prod")})
	_ = e.store.PutBase(ctx, domain.Base{Name: name("gone")})

	if err := e.svc.Adopt(ctx); err != nil {
		t.Fatal(err)
	}
	for n, want := range map[string]string{"here": "node1", "elsewhere": ""} {
		if b, _ := e.store.GetBranch(ctx, name(n)); b.Node != want {
			t.Errorf("branch %s node = %q, want %q", n, b.Node, want)
		}
	}
	for n, want := range map[string]string{"prod": "node1", "gone": ""} {
		if b, _ := e.store.GetBase(ctx, name(n)); b.Node != want {
			t.Errorf("base %s node = %q, want %q", n, b.Node, want)
		}
	}
}

func TestRuntimeInUse_自分のベースかブランチが使っていれば使用中(t *testing.T) {
	e := newEnv(t)
	other := domain.RuntimeRef{Engine: domain.MySQL, Version: "8.0.46"}
	if used, err := e.svc.RuntimeInUse(ctx, mysql84); err != nil || used {
		t.Errorf("empty: %v %v", used, err)
	}
	_ = e.store.PutBase(ctx, domain.Base{Name: name("far"), Node: "node2", Runtime: other})
	_ = e.store.PutBranch(ctx, domain.Branch{Name: name("far-b"), Node: "node2", Runtime: other})
	if used, _ := e.svc.RuntimeInUse(ctx, other); used {
		t.Error("another node's base and branch do not count")
	}
	e.withBase(t)
	if used, _ := e.svc.RuntimeInUse(ctx, mysql84); !used {
		t.Error("own base")
	}
	_ = e.store.PutBranch(ctx, domain.Branch{Name: name("mine"), Node: "node1", Runtime: other})
	if used, _ := e.svc.RuntimeInUse(ctx, other); !used {
		t.Error("own branch")
	}
}

func TestPlaceBranch_dbbranchのidがクラスタと違うノードには置かず理由を409で返す(t *testing.T) {
	e := newEnv(t)
	nodes := e.clustered()
	e.withBase(t)
	nodes.nodes[0].IDProblem = "uid 103 here, uid 109 in the cluster"
	_, err := e.svc.PlaceBranch(ctx, dbbranch.CreateBranchRequest{Name: name("x"), Base: name("prod"), Node: "node1"})
	if !errors.Is(err, domain.ErrConflict) || !strings.Contains(err.Error(), "uid 103") {
		t.Errorf("err = %v", err)
	}
}

func TestPlaceBranch_PostgreSQLとMySQLでエンジン別の予算を使いSetOverheadsとHostMetricsが効く(t *testing.T) {
	e := newEnv(t)
	nodes := e.clustered()
	// 12GB node with 6GB ARC -> 6144 MiB branch budget.
	nodes.nodes[0].MemoryMB = 12288
	nodes.nodes[0].ArcMaxMB = 6144
	e.withBase(t) // mysql84 base "prod"
	_ = e.store.PutBase(ctx, domain.Base{
		Name: name("pgprod"), Node: "node1", Status: domain.BaseReady,
		Runtime:   domain.RuntimeRef{Engine: domain.Postgres, Version: "18.6"},
		Snapshots: []domain.BaseSnapshot{{Name: "s1", CreatedAt: e.now}},
	})
	// Put 15 running PostgreSQL branches: old flat 384MB estimate would refuse #16 (16*384=6144, wait 15*384=5760, 16=6144; with 20 running it refuses!).
	for i := range 20 {
		_ = e.store.PutBranch(ctx, domain.Branch{
			Name: name("pg-" + string(rune('a'+i))), Node: "node1", Status: domain.BranchReady,
			Runtime: domain.RuntimeRef{Engine: domain.Postgres, Version: "18.6"},
		})
	}
	if got, err := e.svc.PlaceBranch(ctx, dbbranch.CreateBranchRequest{Name: name("pg-next"), Base: name("pgprod")}); err != nil || got != "node1" {
		t.Fatalf("21st PG branch should fit (20*192 + 192 = 4032 <= 6144): got=%q err=%v", got, err)
	}

	// Test standard MySQL overhead (448MB -> 576MB/branch): 20*192 + 4*576 = 3840 + 2304 = 6144 -> full!
	e.svc.SetOverheads(map[domain.Engine]int{domain.MySQL: domain.DefaultMySQLStandardOverheadMB})
	for i := range 4 {
		_ = e.store.PutBranch(ctx, domain.Branch{
			Name: name("my-" + string(rune('a'+i))), Node: "node1", Status: domain.BranchReady,
			Runtime: mysql84,
		})
	}
	_, err := e.svc.PlaceBranch(ctx, dbbranch.CreateBranchRequest{Name: name("pg-over"), Base: name("pgprod")})
	if !errors.Is(err, domain.ErrNoCapacity) || !strings.Contains(err.Error(), "mysql: 4×576 MiB") || !strings.Contains(err.Error(), "postgres: 20×192 MiB") {
		t.Fatalf("mixed overflow err = %v", err)
	}

	// Override postgres overhead to 0 via SetOverheads -> 20*128 + 4*576 = 2560 + 2304 = 4864; +128 fits!
	e.svc.SetOverheads(map[domain.Engine]int{domain.MySQL: domain.DefaultMySQLStandardOverheadMB, domain.Postgres: 0})
	if got, err := e.svc.PlaceBranch(ctx, dbbranch.CreateBranchRequest{Name: name("pg-override"), Base: name("pgprod")}); err != nil || got != "node1" {
		t.Fatalf("overridden PG overhead should fit: got=%q err=%v", got, err)
	}
	// Clearing overrides returns to engine defaults (MySQL light, PG 64MB) -> 20*192 + 4*(128+light) fits;
	// adding enough PG branches fills again.
	e.svc.SetOverheads(nil)
	if _, err := e.svc.PlaceBranch(ctx, dbbranch.CreateBranchRequest{Name: name("pg-light-fits"), Base: name("pgprod")}); err != nil {
		t.Fatalf("after SetOverheads(nil) light MySQL leaves room: %v", err)
	}
	mysqlPer := 128 + domain.DefaultMySQLOverheadMB
	remPG := (6144 - 4*mysqlPer) / 192
	for i := 20; i < remPG; i++ {
		_ = e.store.PutBranch(ctx, domain.Branch{
			Name: name("pg-fill-" + string(rune('a'+i-20))), Node: "node1", Status: domain.BranchReady,
			Runtime: domain.RuntimeRef{Engine: domain.Postgres, Version: "18.6"},
		})
	}
	if _, err := e.svc.PlaceBranch(ctx, dbbranch.CreateBranchRequest{Name: name("pg-over"), Base: name("pgprod")}); !errors.Is(err, domain.ErrNoCapacity) {
		t.Fatalf("after filling remaining budget should be full, got %v", err)
	}

	// ResumeBranch checks engine budget and formats breakdown.
	_ = e.store.PutBranch(ctx, domain.Branch{
		Name: name("pg-paused"), Base: name("pgprod"), Node: "node1", Status: domain.BranchPaused,
		Runtime: domain.RuntimeRef{Engine: domain.Postgres, Version: "18.6"},
	})
	if _, err := e.svc.ResumeBranch(ctx, name("pg-paused"), nil); !errors.Is(err, domain.ErrNoCapacity) || !strings.Contains(err.Error(), fmt.Sprintf("postgres: %d×192 MiB", remPG)) {
		t.Fatalf("ResumeBranch err = %v", err)
	}

	// Single-node HostMetrics MemAvailable guard refuses placement when host MemAvailable is too low,
	// and ResumeBranch works when br.Node == "".
	e2 := newEnv(t)
	e2.withBase(t)
	e2.svc.HostMemory = func() (uint64, uint64) { return 12288, 6144 }
	e2.svc.HostMetrics = func() *domain.Metrics {
		return &domain.Metrics{Time: e2.now, MemTotal: 12288 << 20, MemUsed: (12288 - 300) << 20}
	}
	_, err = e2.svc.PlaceBranch(ctx, dbbranch.CreateBranchRequest{Name: name("x"), Base: name("prod")})
	if !errors.Is(err, domain.ErrNoCapacity) || !strings.Contains(err.Error(), "300 MiB available") {
		t.Fatalf("HostMetrics guard err = %v", err)
	}
	_ = e2.store.PutBranch(ctx, domain.Branch{
		Name: name("legacy-paused"), Base: name("prod"), Status: domain.BranchPaused, Runtime: mysql84,
	})
	if _, err := e2.svc.ResumeBranch(ctx, name("legacy-paused"), nil); !errors.Is(err, domain.ErrNoCapacity) || !strings.Contains(err.Error(), "300 MiB available") {
		t.Fatalf("ResumeBranch single-node empty br.Node err = %v", err)
	}

	// PlaceRecreate uses engine-specific overhead: postgres (192 MiB) fits on a replica node with 250 MiB budget, mysql (576 MiB) does not.
	e3 := newEnv(t)
	n3 := e3.clustered()
	n3.nodes[1].MemoryMB = 500 // budget = 375 MiB
	_ = e3.store.PutBase(ctx, domain.Base{
		Name: name("pgbase"), Node: "node1", Status: domain.BaseReady,
		Runtime:      domain.RuntimeRef{Engine: domain.Postgres, Version: "18.6"},
		Snapshots:    []domain.BaseSnapshot{{Name: "s1", CreatedAt: e3.now}},
		ReplicaNodes: &[]string{"node2"},
	})
	_ = e3.store.AddReplica(ctx, name("pgbase"), "s1", "node2")
	_ = e3.store.PutBranch(ctx, domain.Branch{
		Name: name("lostpg"), Base: name("pgbase"), Snapshot: "s1", Node: "node1",
		Status: domain.BranchLost, Runtime: domain.RuntimeRef{Engine: domain.Postgres, Version: "18.6"},
	})
	if got, err := e3.svc.PlaceRecreate(ctx, name("lostpg")); err != nil || got != "node2" {
		t.Fatalf("PlaceRecreate postgres = %q, %v; want node2", got, err)
	}

	// Single-node legacy branch with Node == "" counts against PlaceBranch and ResumeBranch.
	e4 := newEnv(t)
	e4.withBase(t)
	e4.svc.SetOverheads(map[domain.Engine]int{domain.MySQL: domain.DefaultMySQLStandardOverheadMB})
	e4.svc.HostMemory = func() (uint64, uint64) { return 1024, 0 } // budget = 768 MiB
	_ = e4.store.PutBranch(ctx, domain.Branch{
		Name: name("legacy-running"), Base: name("prod"), Status: domain.BranchReady, Runtime: mysql84,
	})
	if _, err := e4.svc.PlaceBranch(ctx, dbbranch.CreateBranchRequest{Name: name("second"), Base: name("prod")}); !errors.Is(err, domain.ErrNoCapacity) || !strings.Contains(err.Error(), "mysql: 1×576 MiB") {
		t.Fatalf("legacy empty Node should be counted in PlaceBranch: %v", err)
	}
	_ = e4.store.PutBranch(ctx, domain.Branch{
		Name: name("legacy-paused"), Base: name("prod"), Status: domain.BranchPaused, Runtime: mysql84,
	})
	if _, err := e4.svc.ResumeBranch(ctx, name("legacy-paused"), nil); !errors.Is(err, domain.ErrNoCapacity) || !strings.Contains(err.Error(), "mysql: 1×576 MiB") {
		t.Fatalf("legacy empty Node should be counted in ResumeBranch: %v", err)
	}

	// External runtime manifest memory_overhead_mb flows through ParseManifest -> DefaultRuntimes -> PlaceBranch.
	oldRuntimes := domain.DefaultRuntimes
	domain.DefaultRuntimes = domain.NewBuiltinRuntimes()
	t.Cleanup(func() { domain.DefaultRuntimes = oldRuntimes })
	mJSON := []byte(`{
		"schema_version": 1, "engine": "clickhouse", "display_name": "ClickHouse",
		"module_version": "0.1.0", "api_version": 1,
		"binary": "/usr/lib/db-branch/runtimes/clickhouse/db-branch-rt-clickhouse",
		"binary_sha256": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"catalog": "/usr/lib/db-branch/runtimes/clickhouse/runtimes.json",
		"catalog_sha256": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"memory_overhead_mb": 600,
		"protocols": [{"name": "http", "primary": true}],
		"capabilities": {"query": true},
		"systemd": {"service_type": "simple", "kill_signal": "SIGTERM", "timeout_stop_sec": 300}
	}`)
	mf, err := domain.ParseManifest(mJSON)
	if err != nil {
		t.Fatal(err)
	}
	if err := domain.DefaultRuntimes.Register(mf.Spec()); err != nil {
		t.Fatal(err)
	}
	e5 := newEnv(t)
	e5.svc.HostMemory = func() (uint64, uint64) { return 800, 0 } // budget = 600 MiB
	_ = e5.store.PutBase(ctx, domain.Base{
		Name: name("ch"), Node: "node1", Status: domain.BaseReady,
		Runtime:   domain.RuntimeRef{Engine: "clickhouse", Version: "25.3"},
		Snapshots: []domain.BaseSnapshot{{Name: "s1", CreatedAt: e5.now}},
	})
	// 128 + 600 = 728 > 600 -> rejected with clickhouse breakdown.
	if _, err := e5.svc.PlaceBranch(ctx, dbbranch.CreateBranchRequest{Name: name("ch1"), Base: name("ch")}); !errors.Is(err, domain.ErrNoCapacity) || !strings.Contains(err.Error(), "728 MiB needed (clickhouse)") {
		t.Fatalf("manifest overhead PlaceBranch err = %v", err)
	}
}
