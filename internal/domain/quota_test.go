package domain_test

import (
	"errors"
	"testing"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
)

func TestUsage_DiskBytesはwrittenとsnapshotsの合計を返し旧ノードはUsedを使う(t *testing.T) {
	u := domain.Usage{Used: 500, Referenced: 2000, Written: 300, Snapshots: 200}
	if got := u.DiskBytes(); got != 500 {
		t.Fatalf("DiskBytes = %d, want 500", got)
	}
	uWrittenOnly := domain.Usage{Used: 400, Written: 400}
	if got := uWrittenOnly.DiskBytes(); got != 400 {
		t.Fatalf("DiskBytes(written only) = %d, want 400", got)
	}
	uSnapOnly := domain.Usage{Used: 250, Snapshots: 250}
	if got := uSnapOnly.DiskBytes(); got != 250 {
		t.Fatalf("DiskBytes(snap only) = %d, want 250", got)
	}
	legacy := domain.Usage{Used: 900, Referenced: 3000}
	if got := legacy.DiskBytes(); got != 900 {
		t.Fatalf("DiskBytes(legacy) = %d, want 900", got)
	}
}

func TestParseQuotaOverrides_ユーザーとチームごとのGiB指定を解釈し不正値を拒否する(t *testing.T) {
	raw := "user:alice@example.com=100\n# comment\nteam-a = 50, bob=25\n"
	got, err := domain.ParseQuotaOverrides(raw)
	if err != nil {
		t.Fatalf("ParseQuotaOverrides error = %v", err)
	}
	if got["user:alice@example.com"] != 100<<30 || got["team-a"] != 50<<30 || got["bob"] != 25<<30 {
		t.Fatalf("got = %v", got)
	}
	if empty, err := domain.ParseQuotaOverrides("  \n "); err != nil || len(empty) != 0 {
		t.Fatalf("empty = %v, %v", empty, err)
	}
	for _, bad := range []string{"alice", "=10", "alice=", "alice=0", "alice=-5", "alice=abc", "alice=17179869184"} {
		if _, err := domain.ParseQuotaOverrides(bad); !errors.Is(err, domain.ErrInvalidQuota) {
			t.Errorf("bad=%q: err=%v, want ErrInvalidQuota", bad, err)
		}
	}
}

func TestDiskLimits_上限判定と80パーセント警告しきい値を判定する(t *testing.T) {
	lim := domain.DiskLimits{
		BranchBytes:   10 << 30,
		UserBytes:     20 << 30,
		TeamBytes:     50 << 30,
		UserOverrides: map[string]uint64{"user:vip@example.com": 100 << 30},
		TeamOverrides: map[string]uint64{"payments": 80 << 30},
	}
	if lim.EffectiveWarnPercent() != 80 {
		t.Fatalf("EffectiveWarnPercent = %d, want 80", lim.EffectiveWarnPercent())
	}
	if got := lim.UserLimitBytes("user:vip@example.com"); got != 100<<30 {
		t.Fatalf("vip limit = %d", got)
	}
	if got := lim.UserLimitBytes("user:bob@example.com"); got != 20<<30 {
		t.Fatalf("bob limit = %d", got)
	}
	if got := lim.TeamLimitBytes("payments"); got != 80<<30 {
		t.Fatalf("payments limit = %d", got)
	}
	if got := lim.TeamLimitBytes("core"); got != 50<<30 {
		t.Fatalf("core limit = %d", got)
	}

	if st, pct := lim.Evaluate(7<<30, 10<<30); st != domain.QuotaStatusOK || pct != 70 {
		t.Fatalf("70%%: got (%q, %.1f)", st, pct)
	}
	if st, pct := lim.Evaluate(8<<30, 10<<30); st != domain.QuotaStatusWarning || pct != 80 {
		t.Fatalf("80%%: got (%q, %.1f)", st, pct)
	}
	if st, pct := lim.Evaluate(10<<30, 10<<30); st != domain.QuotaStatusExceeded || pct != 100 {
		t.Fatalf("100%%: got (%q, %.1f)", st, pct)
	}
	if st, pct := lim.Evaluate(10<<30, 0); st != domain.QuotaStatusOK || pct != 0 {
		t.Fatalf("unlimited: got (%q, %.1f)", st, pct)
	}
}

func TestBuildUsageReport_ブランチとユーザーとチームとBaseを集計し片付け候補と警告を返す(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	now := t0.Add(20 * 24 * time.Hour)
	resetOld := t0.Add(24 * time.Hour)

	bName := func(s string) domain.Name {
		n, err := domain.ParseName(s)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}

	bases := []domain.Base{
		{Name: bName("prod"), Node: "node1", Status: domain.BaseReady, CreatedAt: t0},
	}
	branches := []domain.Branch{
		{
			Name: bName("b-stale-big"), Base: bName("prod"), Node: "node1",
			Owner: "user:alice@example.com", OwnerName: "Alice", OwnerTeam: "payments",
			Status: domain.BranchReady, CreatedAt: t0, ResetAt: &resetOld,
		},
		{
			Name: bName("b-fresh-node2"), Base: bName("prod"), Node: "node2",
			Owner: "user:alice@example.com", OwnerName: "Alice", OwnerTeam: "payments",
			Status: domain.BranchReady, CreatedAt: now.Add(-2 * time.Hour),
		},
		{
			Name: bName("b-bob"), Base: bName("prod"), Node: "node2",
			Owner: "token:t1", OwnerName: "ci-bot",
			Status: domain.BranchPaused, CreatedAt: now.Add(-48 * time.Hour),
		},
	}
	nodes := []domain.Node{
		{
			Name: "node1",
			Usage: map[string]domain.Usage{
				"b-stale-big": {Used: 9 << 30, Written: 6 << 30, Snapshots: 3 << 30, Referenced: 20 << 30},
			},
			BaseUsage: map[string]domain.Usage{
				"prod": {Used: 15 << 30, Referenced: 15 << 30, Written: 12 << 30, Snapshots: 3 << 30},
			},
			BranchAccess: map[string]time.Time{
				"b-stale-big": t0.Add(48 * time.Hour), // 18 days ago
			},
		},
		{
			Name: "node2",
			Usage: map[string]domain.Usage{
				"b-fresh-node2": {Used: 2 << 30, Written: 2 << 30, Snapshots: 0, Referenced: 12 << 30},
				"b-bob":         {Used: 1 << 30, Written: 1 << 30, Snapshots: 0, Referenced: 10 << 30},
			},
			BranchAccess: map[string]time.Time{
				"b-fresh-node2": now.Add(-10 * time.Minute),
			},
		},
	}

	rep := domain.BuildUsageReport(domain.UsageInput{
		Now:        now,
		Bases:      bases,
		Branches:   branches,
		Nodes:      nodes,
		TokenTeams: map[string]string{"token:t1": "payments"},
		Limits: domain.DiskLimits{
			BranchBytes: 10 << 30,
			UserBytes:   10 << 30,
			TeamBytes:   15 << 30,
			WarnPercent: 80,
		},
		StaleAfter: 7 * 24 * time.Hour,
	})

	// Base本体は1つで15GiB、ユーザー/チームの合計(11GiB, 12GiB)には入らない
	if len(rep.Bases) != 1 || rep.Bases[0].TotalBytes != 15<<30 {
		t.Fatalf("bases = %+v", rep.Bases)
	}
	// ブランチは大きい順
	if len(rep.Branches) != 3 || rep.Branches[0].Name != "b-stale-big" || rep.Branches[1].Name != "b-fresh-node2" {
		t.Fatalf("branches order = %+v", rep.Branches)
	}
	if rep.Branches[0].WrittenBytes != 6<<30 || rep.Branches[0].SnapshotsBytes != 3<<30 || rep.Branches[0].TotalBytes != 9<<30 {
		t.Fatalf("b-stale-big bytes = %+v", rep.Branches[0])
	}
	if rep.Branches[0].Status != domain.QuotaStatusWarning || rep.Branches[0].UsagePercent != 90 {
		t.Fatalf("b-stale-big status = %q %.1f", rep.Branches[0].Status, rep.Branches[0].UsagePercent)
	}
	if !rep.Branches[0].LastAccessedAt.Equal(t0.Add(48 * time.Hour)) {
		t.Fatalf("b-stale-big LastAccessedAt = %v", rep.Branches[0].LastAccessedAt)
	}
	// ユーザー: alice (node1 9GiB + node2 2GiB = 11GiB -> exceeded 110%), token:t1 (1GiB)
	if len(rep.Users) != 2 || rep.Users[0].User != "user:alice@example.com" || rep.Users[0].TotalBytes != 11<<30 || rep.Users[0].Status != domain.QuotaStatusExceeded {
		t.Fatalf("users = %+v", rep.Users)
	}
	// チーム: payments = 9+2+1 = 12GiB / 15GiB = 80% (warning)
	if len(rep.Teams) != 1 || rep.Teams[0].Team != "payments" || rep.Teams[0].TotalBytes != 12<<30 || rep.Teams[0].Status != domain.QuotaStatusWarning {
		t.Fatalf("teams = %+v", rep.Teams)
	}
	// 警告リストにbranch(b-stale-big), user(alice), team(payments)が入る
	if len(rep.Warnings) < 3 {
		t.Fatalf("warnings = %+v", rep.Warnings)
	}
	// 片付け候補: 7日以上使われていない b-stale-big が出る (b-fresh-node2, b-bob は除外)
	if len(rep.CleanupCandidates) != 1 || rep.CleanupCandidates[0].Name != "b-stale-big" {
		t.Fatalf("cleanup = %+v", rep.CleanupCandidates)
	}
}

func TestSortUsageReportとLocal入力_各ソート軸と単一ノード集約が動作する(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	reset := t0.Add(3 * time.Hour)
	bName := func(s string) domain.Name { n, _ := domain.ParseName(s); return n }

	rep := domain.BuildUsageReport(domain.UsageInput{
		Bases: []domain.Base{
			{Name: bName("b1"), CreatedAt: t0},
			{Name: bName("b2"), CreatedAt: t0.Add(time.Hour)},
		},
		Branches: []domain.Branch{
			{Name: bName("z-old"), Base: bName("b1"), Owner: "u1", CreatedAt: t0, ResetAt: &reset},
			{Name: bName("a-new"), Base: bName("b2"), Owner: "u2", CreatedAt: t0.Add(2 * time.Hour)},
		},
		LocalUsage: map[string]domain.Usage{
			"z-old": {Used: 100}, // legacy Used fallback
			"a-new": {Used: 500, Written: 400, Snapshots: 100},
		},
		LocalBaseUsage: map[string]domain.Usage{
			"b1": {Used: 1000, Written: 900, Snapshots: 100},
			"b2": {Used: 2000, Written: 1500, Snapshots: 500},
		},
		LocalAccess: map[string]time.Time{
			"a-new": t0.Add(10 * time.Hour),
		},
		Limits: domain.DiskLimits{WarnPercent: 101},
	})
	if rep.WarnPercent != 80 {
		t.Fatalf("WarnPercent = %d, want 80 fallback", rep.WarnPercent)
	}
	if rep.Branches[0].Name != "a-new" || rep.Branches[1].WrittenBytes != 100 {
		t.Fatalf("branches = %+v", rep.Branches)
	}
	if !rep.Branches[1].LastAccessedAt.Equal(reset) {
		t.Fatalf("reset fallback LastAccessedAt = %v", rep.Branches[1].LastAccessedAt)
	}

	domain.SortUsageReport(&rep, "name", "asc")
	if rep.Branches[0].Name != "a-new" || rep.Bases[0].Name != "b1" {
		t.Fatalf("sort name asc: %+v %+v", rep.Branches, rep.Bases)
	}
	domain.SortUsageReport(&rep, "name", "desc")
	if rep.Branches[0].Name != "z-old" || rep.Bases[0].Name != "b2" {
		t.Fatalf("sort name desc: %+v %+v", rep.Branches, rep.Bases)
	}
	domain.SortUsageReport(&rep, "created", "asc")
	if rep.Branches[0].Name != "z-old" || rep.Bases[0].Name != "b1" {
		t.Fatalf("sort created asc: %+v %+v", rep.Branches, rep.Bases)
	}
	domain.SortUsageReport(&rep, "accessed", "desc")
	if rep.Branches[0].Name != "a-new" {
		t.Fatalf("sort accessed desc: %+v", rep.Branches)
	}
}

func TestBuildUsageReport_自ノードのベース使用量を二重計上しない(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	rep := domain.BuildUsageReport(domain.UsageInput{
		Now:       now,
		LocalNode: "n1",
		Bases: []domain.Base{
			{Name: mustName("prod"), Node: "n1", CreatedAt: now.Add(-24 * time.Hour)},
		},
		Nodes: []domain.Node{
			{
				Name:      "n1",
				BaseUsage: map[string]domain.Usage{"prod": {Written: 5 << 30, Snapshots: 1 << 30}},
			},
			{
				Name:      "n2",
				BaseUsage: map[string]domain.Usage{"prod": {Written: 3 << 30, Snapshots: 0}},
			},
		},
		LocalBaseUsage: map[string]domain.Usage{
			"prod": {Written: 6 << 30, Snapshots: 1 << 30},
		},
	})
	if len(rep.Bases) != 1 {
		t.Fatalf("bases count = %d, want 1", len(rep.Bases))
	}
	// n1 (LocalBaseUsage 7GiB overrides heartbeat 6GiB) + n2 (3GiB) = 10GiB, NodeCount = 2
	if rep.Bases[0].NodeCount != 2 || rep.Bases[0].TotalBytes != 10<<30 {
		t.Fatalf("base prod = %+v, want NodeCount=2 TotalBytes=10GiB", rep.Bases[0])
	}
}

