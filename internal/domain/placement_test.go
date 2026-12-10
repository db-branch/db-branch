package domain_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
)

func up(name string, memMB uint64) domain.Node {
	return domain.Node{Name: name, LastSeen: now, MemoryMB: memMB}
}

func on(node string, n int) []domain.Branch {
	out := make([]domain.Branch, n)
	for i := range out {
		out[i] = domain.Branch{Node: node}
	}
	return out
}

func place(t *testing.T, p domain.Placement) string {
	t.Helper()
	got, err := p.Choose()
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestPlacement_スナップショットを持つノードのうちブランチの少ないノードを選ぶ(t *testing.T) {
	p := domain.Placement{
		Nodes:      []domain.Node{up("a", 8192), up("b", 8192), up("c", 8192)},
		Branches:   append(on("a", 1), on("b", 3)...),
		Candidates: []string{"a", "b"},
		BranchMB:   384, Now: now, DownAfter: 30 * time.Second,
	}
	if got := place(t, p); got != "a" {
		t.Errorf("chose %s, want a (c has no snapshot, b is busier)", got)
	}
}

func TestPlacement_同数なら名前順で決まる(t *testing.T) {
	p := domain.Placement{
		Nodes: []domain.Node{up("b", 0), up("a", 0)}, Candidates: []string{"b", "a"},
		BranchMB: 384, Now: now, DownAfter: 30 * time.Second,
	}
	if got := place(t, p); got != "a" {
		t.Errorf("chose %s", got)
	}
}

func TestPlacement_停止中とメモリ予算を超えるノードは選ばない(t *testing.T) {
	down := up("a", 8192)
	down.LastSeen = now.Add(-time.Minute)
	// 4096MB * 3/4 = 3072MB = 8 branches of 384MB.
	p := domain.Placement{
		Nodes:      []domain.Node{down, up("b", 4096), up("c", 4096)},
		Branches:   append(on("b", 8), on("c", 7)...),
		Candidates: []string{"a", "b", "c"},
		BranchMB:   384, Now: now, DownAfter: 30 * time.Second,
	}
	if got := place(t, p); got != "c" {
		t.Errorf("chose %s, want c", got)
	}
	p.Branches = append(p.Branches, domain.Branch{Node: "c"})
	if _, err := p.Choose(); !errors.Is(err, domain.ErrNoCapacity) {
		t.Errorf("all full: %v", err)
	}
}

func TestPlacement_メモリ量が未登録のノードは数だけで比べる(t *testing.T) {
	p := domain.Placement{Nodes: []domain.Node{up("a", 0)}, Branches: on("a", 100), Candidates: []string{"a"}, BranchMB: 384, Now: now, DownAfter: time.Minute}
	if got := place(t, p); got != "a" {
		t.Errorf("chose %s", got)
	}
}

func TestPlacement_候補が一つもなければ理由を返す(t *testing.T) {
	p := domain.Placement{Nodes: []domain.Node{up("a", 0)}, Candidates: []string{"gone"}, Now: now, DownAfter: time.Minute}
	if _, err := p.Choose(); !errors.Is(err, domain.ErrNoCapacity) {
		t.Errorf("err = %v", err)
	}
}

func TestPlacement_指定されたノードは候補にあり使えるときだけ受け付ける(t *testing.T) {
	p := domain.Placement{
		Nodes: []domain.Node{up("a", 0), up("b", 0)}, Candidates: []string{"a", "b"},
		Branches: on("a", 5), Now: now, DownAfter: time.Minute, Want: "a",
	}
	if got := place(t, p); got != "a" {
		t.Errorf("chose %s, want the requested a", got)
	}
	p.Want = "c"
	if _, err := p.Choose(); !errors.Is(err, domain.ErrNoCapacity) {
		t.Errorf("node without the snapshot: %v", err)
	}
}

func TestPlacement_ARCの上限を上げたノードにはブランチを詰め込まない(t *testing.T) {
	// 8192MB with a 4096MB ARC leaves 4096MB, below the 6144MB of MemoryShare: 10 branches of 384MB.
	big := up("a", 8192)
	big.ArcMaxMB = 4096
	plain := up("b", 8192)
	p := domain.Placement{
		Nodes: []domain.Node{big, plain}, Branches: on("a", 10), Candidates: []string{"a"},
		BranchMB: 384, Now: now, DownAfter: time.Minute,
	}
	if _, err := p.Choose(); !errors.Is(err, domain.ErrNoCapacity) {
		t.Errorf("11th branch on the node with the raised ARC: %v", err)
	}
	p.Branches = on("a", 9)
	if got := place(t, p); got != "a" {
		t.Errorf("10th branch: chose %s", got)
	}
	// The same node without the cap reported keeps the old 75% budget (16 branches).
	p.Nodes, p.Candidates, p.Branches = []domain.Node{plain}, []string{"b"}, on("b", 15)
	if got := place(t, p); got != "b" {
		t.Errorf("chose %s", got)
	}
}

func TestBranchBudgetMB_ARCが小さくてもOSの取り分は削らない(t *testing.T) {
	n := up("a", 8192)
	n.ArcMaxMB = 1024
	if got := n.BranchBudgetMB(); got != 6144 {
		t.Errorf("small ARC: %v", got)
	}
	n.ArcMaxMB = 9000
	if got := n.BranchBudgetMB(); got != 0 {
		t.Errorf("ARC larger than memory: %v", got)
	}
}

func withDistro(n domain.Node, d string) domain.Node {
	n.System.Distro = d
	return n
}

func TestPlacement_PostgreSQLは元と同じディストリビューションのノードだけに置く(t *testing.T) {
	p := domain.Placement{
		Nodes:      []domain.Node{withDistro(up("a", 0), "ubuntu-26.04"), withDistro(up("b", 0), "ubuntu-24.04"), up("c", 0)},
		Branches:   on("b", 2),
		Candidates: []string{"a", "b", "c"},
		Distro:     "ubuntu-24.04", Now: now, DownAfter: 30 * time.Second,
	}
	if got := place(t, p); got != "c" {
		t.Errorf("chose %s, want c (a differs; c does not report its distro, b is busier)", got)
	}
	p.Candidates = []string{"a", "b"}
	if got := place(t, p); got != "b" {
		t.Errorf("chose %s, want b", got)
	}
}

func TestPlacement_別ディストリビューションしか無いときはcollationの理由つきの409になる(t *testing.T) {
	p := domain.Placement{
		Nodes:      []domain.Node{withDistro(up("a", 0), "ubuntu-26.04")},
		Candidates: []string{"a"}, Distro: "ubuntu-24.04", Want: "a", Now: now, DownAfter: 30 * time.Second,
	}
	_, err := p.Choose()
	if !errors.Is(err, domain.ErrConflict) || !strings.Contains(err.Error(), "collation") || !strings.Contains(err.Error(), "ubuntu-24.04") {
		t.Errorf("err = %v", err)
	}
	p.Want = ""
	if _, err := p.Choose(); !errors.Is(err, domain.ErrConflict) {
		t.Errorf("auto: err = %v", err)
	}
	p.Nodes[0].LastSeen = now.Add(-time.Hour)
	if _, err := p.Choose(); !errors.Is(err, domain.ErrNoCapacity) {
		t.Errorf("down: err = %v", err)
	}
}

func TestSameDistro_どちらかが不明なら妨げない(t *testing.T) {
	for _, c := range []struct {
		want, have string
		ok         bool
	}{{"", "x", true}, {"x", "", true}, {"x", "x", true}, {"x", "y", false}} {
		if got := domain.SameDistro(c.want, c.have); got != c.ok {
			t.Errorf("SameDistro(%q,%q) = %v", c.want, c.have, got)
		}
	}
}

func TestCollationBound_PostgreSQLだけが依存する(t *testing.T) {
	if !domain.CollationBound(domain.Postgres) || domain.CollationBound(domain.MySQL) {
		t.Error("only postgres depends on OS collations")
	}
}

func TestNodeSystem_OrUnknown_報告のない項目をunknownにする(t *testing.T) {
	got := domain.NodeSystem{Kernel: "6.8.0"}.OrUnknown()
	if got.Kernel != "6.8.0" || got.Distro != "unknown" || got.OS != "unknown" || got.ZFS != "unknown" {
		t.Errorf("got %+v", got)
	}
}

func TestOriginDistro_記録があればそれ_なければ担当ノードがいま報告する値_MySQLは見ない(t *testing.T) {
	nodes := []domain.Node{
		{Name: "a", System: domain.NodeSystem{Distro: "ubuntu-24.04"}},
		{Name: "b", System: domain.NodeSystem{Distro: "ubuntu-26.04"}},
	}
	pg := domain.RuntimeRef{Engine: domain.Postgres, Version: "18.6"}
	my := domain.RuntimeRef{Engine: domain.MySQL, Version: "8.4.13"}
	for _, tc := range []struct {
		name string
		base domain.Base
		snap domain.BaseSnapshot
		want string
	}{
		{"記録あり", domain.Base{Node: "a", Runtime: pg}, domain.BaseSnapshot{Distro: "ubuntu-26.04"}, "ubuntu-26.04"},
		{"記録なしは担当ノードの値", domain.Base{Node: "a", Runtime: pg}, domain.BaseSnapshot{}, "ubuntu-24.04"},
		{"担当ノードが一覧にない", domain.Base{Node: "z", Runtime: pg}, domain.BaseSnapshot{}, ""},
		{"MySQLは空", domain.Base{Node: "a", Runtime: my}, domain.BaseSnapshot{Distro: "ubuntu-26.04"}, ""},
	} {
		if got := domain.OriginDistro(tc.base, tc.snap, nodes); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestPlacement_BranchPausedはメモリ計上しない(t *testing.T) {
	// 4096MB * 3/4 = 3072MB = 8 branches of 384MB.
	paused := on("a", 8)
	for i := range paused {
		paused[i].Status = domain.BranchPaused
	}
	p := domain.Placement{
		Nodes: []domain.Node{up("a", 4096)}, Candidates: []string{"a"}, Branches: paused,
		BranchMB: 384, Now: now, DownAfter: 30 * time.Second,
	}
	if got := place(t, p); got != "a" {
		t.Errorf("chose %s; paused branches hold no memory", got)
	}
	p.Branches = append(p.Branches, on("a", 8)...)
	if _, err := p.Choose(); !errors.Is(err, domain.ErrNoCapacity) {
		t.Errorf("err = %v, want ErrNoCapacity: 8 running branches fill the budget", err)
	}
}

func TestPlacement_NodeFitsは指定ノードにもう1台入るかを返す(t *testing.T) {
	p := domain.Placement{
		Nodes: []domain.Node{up("a", 4096)}, Branches: on("a", 8),
		BranchMB: 384, Now: now, DownAfter: 30 * time.Second,
	}
	if p.NodeFits("a") {
		t.Error("a is full")
	}
	p.Branches = on("a", 7)
	if !p.NodeFits("a") {
		t.Error("a has room for one more")
	}
	if p.NodeFits("zzz") {
		t.Error("unknown node cannot take a branch")
	}
}

func withRTModule(n domain.Node, mod string) domain.Node {
	n.RuntimeModules = append(n.RuntimeModules, mod)
	return n
}

func TestPlacement_外付けエンジンを持つノードだけを候補にし持たないノード指定は理由付きで拒否する(t *testing.T) {
	n1 := withRTModule(up("a", 8192), "rt-clickhouse 0.2.0")
	n2 := up("b", 8192) // clickhouse module missing
	n3 := withRTModule(up("c", 8192), "rt-clickhouse 0.2.0")
	p := domain.Placement{
		Nodes:      []domain.Node{n1, n2, n3},
		Branches:   on("a", 2),
		Candidates: []string{"a", "b", "c"},
		Engine:     "clickhouse",
		BranchMB:   384, Now: now, DownAfter: 30 * time.Second,
	}
	if got := place(t, p); got != "c" {
		t.Errorf("chose %s, want c (b lacks module, a is busier)", got)
	}
	p.Want = "b"
	if _, err := p.Choose(); !errors.Is(err, domain.ErrConflict) || !strings.Contains(err.Error(), "clickhouse") {
		t.Errorf("explicit node without module: err = %v, want ErrConflict naming clickhouse", err)
	}
	p.Want = ""
	p.Candidates = []string{"b"}
	if _, err := p.Choose(); !errors.Is(err, domain.ErrConflict) || !strings.Contains(err.Error(), "clickhouse") {
		t.Errorf("all candidates lack module: err = %v, want ErrConflict naming clickhouse", err)
	}
}

func branchOn(node string, engine domain.Engine, status domain.BranchStatus) domain.Branch {
	return domain.Branch{
		Node:    node,
		Runtime: domain.RuntimeRef{Engine: engine},
		Status:  status,
	}
}

func repeatBranch(node string, engine domain.Engine, status domain.BranchStatus, n int) []domain.Branch {
	out := make([]domain.Branch, n)
	for i := range out {
		out[i] = branchOn(node, engine, status)
	}
	return out
}

func TestPlacement_エンジンごとの見積もりで配置可否と予算内訳を判定する(t *testing.T) {
	// 12GB node with 6GB ARC cap -> BranchBudgetMB = 6144 MiB.
	// MySQL (default light): 128 + DefaultMySQLOverheadMB.
	// PostgreSQL: 128 + 64 = 192 MiB (32 fit = 6144, 33rd = 6336 > 6144).
	node12G := domain.Node{Name: "a", LastSeen: now, MemoryMB: 12288, ArcMaxMB: 6144}
	mysqlPer := 128 + domain.DefaultMySQLOverheadMB
	mysqlMax := 6144 / mysqlPer

	cases := []struct {
		name      string
		node      domain.Node
		branches  []domain.Branch
		engine    domain.Engine
		overheads map[domain.Engine]int
		wantOK    bool
		wantMsg   []string
	}{
		{
			name:     "MySQL既定見積もりで満杯なら次の1本は不可",
			node:     node12G,
			branches: repeatBranch("a", domain.MySQL, domain.BranchReady, mysqlMax),
			engine:   domain.MySQL,
			wantOK:   false,
			wantMsg: []string{
				fmt.Sprintf("mysql: %d×%d MiB", mysqlMax, mysqlPer),
				fmt.Sprintf("%d MiB used", mysqlMax*mysqlPer),
				fmt.Sprintf("%d MiB needed (mysql)", mysqlPer),
				"6144 MiB budget",
			},
		},
		{
			name:     "MySQL既定見積もりで空きがあれば可",
			node:     node12G,
			branches: repeatBranch("a", domain.MySQL, domain.BranchReady, mysqlMax-1),
			engine:   domain.MySQL,
			wantOK:   true,
		},
		{
			name:      "MySQLがstandard固定分448MiBのとき10本なら11本目は不可",
			node:      node12G,
			branches:  repeatBranch("a", domain.MySQL, domain.BranchReady, 10),
			engine:    domain.MySQL,
			overheads: map[domain.Engine]int{domain.MySQL: domain.DefaultMySQLStandardOverheadMB},
			wantOK:    false,
			wantMsg:   []string{"mysql: 10×576 MiB", "5760 MiB used", "576 MiB needed (mysql)", "6144 MiB budget"},
		},
		{
			name:     "PostgreSQLのみ15本でも16本目が可",
			node:     node12G,
			branches: repeatBranch("a", domain.Postgres, domain.BranchReady, 15),
			engine:   domain.Postgres,
			wantOK:   true,
		},
		{
			name:     "PostgreSQLのみ32本なら33本目は不可",
			node:     node12G,
			branches: repeatBranch("a", domain.Postgres, domain.BranchReady, 32),
			engine:   domain.Postgres,
			wantOK:   false,
			wantMsg:  []string{"postgres: 32×192 MiB", "6144 MiB used", "192 MiB needed (postgres)", "6144 MiB budget"},
		},
		{
			name: "MySQLとPostgreSQLの混在で予算内なら可",
			node: node12G,
			// 5*576 (2880) + 16*192 (3072) = 5952 + 192 (pg) = 6144 <= 6144
			branches: append(
				repeatBranch("a", domain.MySQL, domain.BranchReady, 5),
				repeatBranch("a", domain.Postgres, domain.BranchReady, 16)...,
			),
			overheads: map[domain.Engine]int{domain.MySQL: domain.DefaultMySQLStandardOverheadMB},
			engine:    domain.Postgres,
			wantOK:    true,
		},
		{
			name: "MySQLとPostgreSQLの混在で予算超過なら両エンジンの内訳を出して不可",
			node: node12G,
			// 5*576 (2880) + 17*192 (3264) = 6144; +192 pg = 6336 > 6144
			branches: append(
				repeatBranch("a", domain.MySQL, domain.BranchReady, 5),
				repeatBranch("a", domain.Postgres, domain.BranchReady, 17)...,
			),
			overheads: map[domain.Engine]int{domain.MySQL: domain.DefaultMySQLStandardOverheadMB},
			engine:    domain.Postgres,
			wantOK:    false,
			wantMsg:   []string{"mysql: 5×576 MiB", "postgres: 17×192 MiB", "6144 MiB used", "192 MiB needed (postgres)", "6144 MiB budget"},
		},
		{
			name: "一時停止中のブランチは数えない",
			node: node12G,
			branches: append(
				repeatBranch("a", domain.MySQL, domain.BranchPaused, 20),
				repeatBranch("a", domain.Postgres, domain.BranchReady, 15)...,
			),
			engine: domain.Postgres,
			wantOK: true,
		},
		{
			name: "ランタイムモジュールはマニフェスト宣言値を使い未宣言は256MBを使う",
			node: domain.Node{
				Name: "a", LastSeen: now, MemoryMB: 2048, // budget = 1536
				RuntimeModules: []string{"rt-declared 0.1.0", "rt-undeclared 0.1.0"},
			},
			// declared: 128+512=640 (2 = 1280); undeclared: 128+256=384 -> 1280+384 = 1664 > 1536
			branches: []domain.Branch{
				branchOn("a", "declared", domain.BranchReady),
				branchOn("a", "declared", domain.BranchReady),
			},
			engine:  "undeclared",
			wantOK:  false,
			wantMsg: []string{"declared: 2×640 MiB", "1280 MiB used", "384 MiB needed (undeclared)", "1536 MiB budget"},
		},
		{
			name: "管理者の上書き設定が0MBのときも正しく反映される",
			node: domain.Node{Name: "a", LastSeen: now, MemoryMB: 1024}, // budget = 768
			branches: repeatBranch("a", domain.Postgres, domain.BranchReady, 5),
			engine:    domain.Postgres,
			overheads: map[domain.Engine]int{domain.Postgres: 0},
			wantOK:    true, // 6 * 128 = 768 <= 768
		},
	}

	swapDefaultRuntimes(t)
	if err := domain.DefaultRuntimes.Register(domain.EngineSpec{Engine: "declared", MemoryOverheadMB: 512}); err != nil {
		t.Fatal(err)
	}
	if err := domain.DefaultRuntimes.Register(domain.EngineSpec{Engine: "undeclared"}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := domain.Placement{
				Nodes:      []domain.Node{tc.node},
				Branches:   tc.branches,
				Candidates: []string{tc.node.Name},
				CacheMB:    128,
				Overheads:  tc.overheads,
				Engine:     tc.engine,
				Now:        now,
				DownAfter:  30 * time.Second,
			}
			got, err := p.Choose()
			if tc.wantOK {
				if err != nil || got != tc.node.Name {
					t.Fatalf("Choose() = %q, %v; want %q, nil", got, err, tc.node.Name)
				}
				return
			}
			if !errors.Is(err, domain.ErrNoCapacity) {
				t.Fatalf("Choose() err = %v, want ErrNoCapacity", err)
			}
			for _, sub := range tc.wantMsg {
				if !strings.Contains(err.Error(), sub) {
					t.Errorf("err %q missing %q", err.Error(), sub)
				}
			}
		})
	}
}

func TestPlacement_実測MemAvailableが不足しているときは見積もり上入っても安全策で拒否する(t *testing.T) {
	node := domain.Node{
		Name: "a", LastSeen: now, MemoryMB: 12288, ArcMaxMB: 6144,
		// Total 12 GiB, used 11.7 GiB -> only ~307 MiB available (< 192 + 256 reserve = 448 MiB).
		Metrics: &domain.Metrics{
			Time:     now,
			MemTotal: 12288 << 20,
			MemUsed:  (12288 - 300) << 20,
		},
	}
	p := domain.Placement{
		Nodes:      []domain.Node{node},
		Branches:   repeatBranch("a", domain.Postgres, domain.BranchReady, 2),
		Candidates: []string{"a"},
		CacheMB:    128,
		Engine:     domain.Postgres,
		Now:        now,
		DownAfter:  30 * time.Second,
	}
	_, err := p.Choose()
	if !errors.Is(err, domain.ErrNoCapacity) {
		t.Fatalf("Choose() = %v, want ErrNoCapacity", err)
	}
	for _, sub := range []string{"300 MiB available", "192 MiB needed (postgres)", "256 MiB reserve", "postgres: 2×192 MiB"} {
		if !strings.Contains(err.Error(), sub) {
			t.Errorf("err %q missing %q", err.Error(), sub)
		}
	}

	// With enough available memory (e.g. 600 MiB >= 192 + 256), placement succeeds.
	node.Metrics.MemUsed = (12288 - 600) << 20
	p.Nodes = []domain.Node{node}
	if got := place(t, p); got != "a" {
		t.Errorf("Choose() = %q, want a", got)
	}

	// MemUsed >= MemTotal clamps available memory to 0 rather than underflowing.
	node.Metrics.MemUsed = node.Metrics.MemTotal + (100 << 20)
	p.Nodes = []domain.Node{node}
	_, err = p.Choose()
	if !errors.Is(err, domain.ErrNoCapacity) || !strings.Contains(err.Error(), "0 MiB available") {
		t.Errorf("underflow clamp: err = %v", err)
	}

	// Fractional MiB available (e.g. 447.6 MiB < 192+256=448) truncates rather than rounding up to "448 < ...".
	node.Metrics.MemUsed = node.Metrics.MemTotal - (447<<20 + 600<<10)
	p.Nodes = []domain.Node{node}
	_, err = p.Choose()
	if !errors.Is(err, domain.ErrNoCapacity) || !strings.Contains(err.Error(), "447 MiB available < 192 MiB needed") {
		t.Errorf("floor truncation: err = %v", err)
	}

	// Stale Metrics (older than DownAfter) are ignored by the MemAvailable guard.
	node.Metrics.Time = now.Add(-time.Minute)
	p.Nodes = []domain.Node{node}
	if got := place(t, p); got != "a" {
		t.Errorf("stale metrics should be ignored: got %q", got)
	}

	// EngineBudget enforces engine overhead even when CacheMB is 0 and Overheads is nil.
	pZeroCache := domain.Placement{
		Nodes:        []domain.Node{{Name: "a", LastSeen: now, MemoryMB: 200}}, // budget = 150
		Candidates:   []string{"a"},
		EngineBudget: true,
		Engine:       domain.MySQL, // 0 + DefaultMySQLOverheadMB (160) > 150
		Now:          now,
		DownAfter:    30 * time.Second,
	}
	if _, err := pZeroCache.Choose(); !errors.Is(err, domain.ErrNoCapacity) || !strings.Contains(err.Error(), fmt.Sprintf("%d MiB needed (mysql)", domain.DefaultMySQLOverheadMB)) {
		t.Errorf("EngineBudget with CacheMB=0: err = %v", err)
	}

	// MemoryMB == 0 ignores Metrics as well.
	pNoMem := p
	pNoMem.Nodes = []domain.Node{{Name: "a", LastSeen: now, MemoryMB: 0, Metrics: node.Metrics}}
	pNoMem.Nodes[0].Metrics.Time = now
	if got := place(t, pNoMem); got != "a" {
		t.Errorf("MemoryMB=0 should ignore Metrics: got %q", got)
	}
}

func TestPlacement_CheckNodeとCheckExtraとWant拒否理由(t *testing.T) {
	n := domain.Node{Name: "a", LastSeen: now, MemoryMB: 1024} // budget = 768
	p := domain.Placement{
		Nodes:      []domain.Node{n},
		Branches:   repeatBranch("a", domain.MySQL, domain.BranchReady, 1),
		Candidates: []string{"b"},
		CacheMB:    128,
		Overheads:  map[domain.Engine]int{domain.MySQL: domain.DefaultMySQLStandardOverheadMB},
		Engine:     domain.MySQL,
		Want:       "a",
		Now:        now,
		DownAfter:  30 * time.Second,
	}
	// CheckNode: 1*576 + 576 > 768
	if err := p.CheckNode("a"); !errors.Is(err, domain.ErrNoCapacity) || !strings.Contains(err.Error(), "mysql: 1×576 MiB") {
		t.Errorf("CheckNode(a) = %v", err)
	}
	if err := p.CheckNode("missing"); !errors.Is(err, domain.ErrNoCapacity) || !strings.Contains(err.Error(), "unknown") {
		t.Errorf("CheckNode(missing) = %v", err)
	}
	// CheckExtra: 576 + 384 = 960 > 768
	if err := p.CheckExtra("a", 384, "3 temporary merge instances"); !errors.Is(err, domain.ErrNoCapacity) || !strings.Contains(err.Error(), "384 MiB needed (3 temporary merge instances)") {
		t.Errorf("CheckExtra(a) = %v", err)
	}
	if err := p.CheckExtra("a", 128, "small"); err != nil {
		t.Errorf("CheckExtra(small) = %v", err)
	}
	if err := p.CheckExtra("missing", 384, "missing"); err != nil {
		t.Errorf("CheckExtra(missing) = %v", err)
	}
	// Want lacks snapshot
	if _, err := p.Choose(); !errors.Is(err, domain.ErrNoCapacity) || !strings.Contains(err.Error(), "a: lacks snapshot") {
		t.Errorf("Want lacks snapshot: err = %v", err)
	}
	// Want unknown node
	p.Want = "ghost"
	if _, err := p.Choose(); !errors.Is(err, domain.ErrNoCapacity) || !strings.Contains(err.Error(), "ghost: unknown node") {
		t.Errorf("Want unknown: err = %v", err)
	}
	// Candidate down + unknown candidate
	p.Want = ""
	down := n
	down.LastSeen = now.Add(-time.Hour)
	p.Nodes = []domain.Node{down}
	p.Candidates = []string{"a", "ghost"}
	if _, err := p.Choose(); !errors.Is(err, domain.ErrNoCapacity) || !strings.Contains(err.Error(), "a: down; ghost: unknown node") {
		t.Errorf("mixed reasons: err = %v", err)
	}
}
