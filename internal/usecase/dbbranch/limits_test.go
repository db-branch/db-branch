package dbbranch_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/usecase/dbbranch"
)

func (e *env) limits(l dbbranch.Limits) { e.svc.ResourceLimits = func() dbbranch.Limits { return l } }

func (e *env) pool(size, free uint64) {
	e.svc.PoolSpace = func(context.Context) (uint64, uint64, error) { return size, free, nil }
}

func create(e *env, n, owner string, ttl time.Duration) error {
	_, err := e.svc.CreateBranch(ctx, dbbranch.CreateBranchRequest{Name: name(n), Base: name("prod"), Owner: owner, TTL: ttl}, nil)
	return err
}

func TestCreateBranch_refquotaをブランチのデータセットに設定する(t *testing.T) {
	e := newEnv(t)
	e.withBase(t)
	rec := &setPropsRecorder{}
	e.svc.Lineage = rec
	e.limits(dbbranch.Limits{RefQuotaBytes: 5 << 30})
	if err := create(e, "a", "", 0); err != nil {
		t.Fatal(err)
	}
	if got := rec.sets["tank/db-branch/branches/a"]["refquota"]; got != "5368709120" {
		t.Errorf("refquota = %q, sets = %v", got, rec.sets)
	}
}

func TestCreateBranch_refquotaが無制限なら何も設定しない(t *testing.T) {
	e := newEnv(t)
	e.withBase(t)
	rec := &setPropsRecorder{}
	e.svc.Lineage = rec
	if err := create(e, "a", "", 0); err != nil {
		t.Fatal(err)
	}
	if len(rec.sets) != 0 {
		t.Errorf("sets = %v", rec.sets)
	}
}

func TestCreateBranch_プール残量が1GiB未満なら拒否する(t *testing.T) {
	e := newEnv(t)
	e.withBase(t)
	e.pool(100<<30, 1<<30-1)
	if err := create(e, "a", "", 0); !errors.Is(err, domain.ErrNoSpace) {
		t.Fatalf("err = %v, want ErrNoSpace", err)
	}
	if _, err := e.store.GetBranch(ctx, name("a")); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("nothing is reserved: %v", err)
	}
}

func TestCreateBranch_プール残量が10パーセント未満なら拒否し以上なら通す(t *testing.T) {
	e := newEnv(t)
	e.withBase(t)
	e.pool(1000<<30, 99<<30)
	if err := create(e, "a", "", 0); !errors.Is(err, domain.ErrNoSpace) {
		t.Fatalf("below 10%%: %v", err)
	}
	e.pool(1000<<30, 100<<30)
	if err := create(e, "a", "", 0); err != nil {
		t.Fatalf("at 10%%: %v", err)
	}
}

func TestCreateBranch_残量が分からないプールでは止めない(t *testing.T) {
	e := newEnv(t)
	e.withBase(t)
	e.pool(0, 0)
	if err := create(e, "a", "", 0); err != nil {
		t.Fatal(err)
	}
}

func TestCreateBranch_プール残量の取得に失敗したらそのエラーを返す(t *testing.T) {
	e := newEnv(t)
	e.withBase(t)
	boom := errors.New("zfs get failed")
	e.svc.PoolSpace = func(context.Context) (uint64, uint64, error) { return 0, 0, boom }
	if err := create(e, "a", "", 0); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
}

func TestCreateBranch_ユーザー別の最大ブランチ数を超えたら拒否する(t *testing.T) {
	e := newEnv(t)
	e.withBase(t)
	e.limits(dbbranch.Limits{MaxBranchesPerUser: 2})
	for _, n := range []string{"a", "b"} {
		if err := create(e, n, "alice", 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := create(e, "c", "alice", 0); !errors.Is(err, domain.ErrQuotaExceeded) {
		t.Fatalf("third of alice: %v", err)
	}
	if err := create(e, "d", "bob", 0); err != nil {
		t.Errorf("another user is not affected: %v", err)
	}
	if err := create(e, "e", "", 0); err != nil {
		t.Errorf("a branch without an owner is not limited per user: %v", err)
	}
}

func TestCreateBranch_最大TTLを超える指定は拒否し指定なしは最大TTLにする(t *testing.T) {
	e := newEnv(t)
	e.withBase(t)
	e.limits(dbbranch.Limits{MaxTTL: 48 * time.Hour})
	if err := create(e, "a", "", 72*time.Hour); !errors.Is(err, domain.ErrInvalidTTL) {
		t.Fatalf("over the maximum: %v", err)
	}
	if err := create(e, "b", "", 0); err != nil {
		t.Fatal(err)
	}
	b, _ := e.store.GetBranch(ctx, name("b"))
	if b.ExpiresAt == nil || !b.ExpiresAt.Equal(e.now.Add(48*time.Hour)) {
		t.Errorf("expires = %v, want now+48h", b.ExpiresAt)
	}
	if err := create(e, "c", "", 24*time.Hour); err != nil {
		t.Errorf("within the maximum: %v", err)
	}
}

func TestExtendBranch_最大TTLを超える延長は拒否する(t *testing.T) {
	e := newEnv(t)
	e.withBase(t)
	e.withBranch(t, "a")
	e.limits(dbbranch.Limits{MaxTTL: 48 * time.Hour})
	if _, err := e.svc.ExtendBranch(ctx, name("a"), 72*time.Hour); !errors.Is(err, domain.ErrInvalidTTL) {
		t.Fatalf("err = %v", err)
	}
	if _, err := e.svc.ExtendBranch(ctx, name("a"), 24*time.Hour); err != nil {
		t.Fatal(err)
	}
}

func TestCreateBase_LoadBase_CreateCheckpoint_RefreshBaseもプール残量が足りなければ拒否する(t *testing.T) {
	e := newEnv(t)
	e.withBase(t)
	e.withBranch(t, "a")
	e.svc.Lineage = &setPropsRecorder{}
	e.pool(100<<30, 1<<20)
	if _, err := e.svc.CreateBase(ctx, dbbranch.CreateBaseRequest{Name: name("other"), Runtime: mysql84, Dump: "/d.sql"}, nil); !errors.Is(err, domain.ErrNoSpace) {
		t.Errorf("CreateBase: %v", err)
	}
	if err := e.svc.LoadBase(ctx, name("prod"), "/d.sql", nil); !errors.Is(err, domain.ErrNoSpace) {
		t.Errorf("LoadBase: %v", err)
	}
	if _, err := e.svc.CreateCheckpoint(ctx, name("a"), "cp"); !errors.Is(err, domain.ErrNoSpace) {
		t.Errorf("CreateCheckpoint: %v", err)
	}
}

func TestRefreshBase_プール残量が足りなければダンプせずに拒否する(t *testing.T) {
	e := newEnv(t)
	d := e.withRefresh(t)
	e.pool(100<<30, 1<<20)
	if err := e.svc.RefreshBase(ctx, name("prod"), nil); !errors.Is(err, domain.ErrNoSpace) {
		t.Fatalf("err = %v", err)
	}
	if len(d.jobs) != 0 {
		t.Errorf("dumped %d times", len(d.jobs))
	}
}

func TestCreateBranch_hardLimit有効時のみBranchBytesをZFSrefquotaに設定する(t *testing.T) {
	e := newEnv(t)
	e.withBase(t)
	rec := &setPropsRecorder{}
	e.svc.Lineage = rec
	e.limits(dbbranch.Limits{Disk: domain.DiskLimits{BranchBytes: 5 << 30, HardLimit: false}})
	if err := create(e, "soft", "", 0); err != nil {
		t.Fatal(err)
	}
	if _, ok := rec.sets["tank/db-branch/branches/soft"]["refquota"]; ok {
		t.Fatalf("soft limit must not set ZFS refquota: %v", rec.sets)
	}
	e.limits(dbbranch.Limits{Disk: domain.DiskLimits{BranchBytes: 5 << 30, HardLimit: true}})
	if err := create(e, "hard", "", 0); err != nil {
		t.Fatal(err)
	}
	if got := rec.sets["tank/db-branch/branches/hard"]["refquota"]; got != "5368709120" {
		t.Fatalf("hard refquota = %q, sets = %v", got, rec.sets)
	}
}

func TestCreateBranch_ユーザーとチームのディスククォータ超過でErrDiskQuotaExceededを返す(t *testing.T) {
	e := newEnv(t)
	e.withBase(t)
	e.svc.CachedUsage = func() (map[string]domain.Usage, map[string]domain.Usage, map[string]time.Time, time.Time) {
		return map[string]domain.Usage{
			"b-alice": {Used: 7 << 30, Written: 5 << 30, Snapshots: 2 << 30},
			"b-ci":    {Used: 4 << 30, Written: 4 << 30},
		}, nil, nil, e.now
	}
	e.svc.TokenTeams = func(context.Context) map[string]string {
		return map[string]string{"token:ci1": "payments"}
	}
	_ = e.store.PutBranch(ctx, domain.Branch{Name: name("b-alice"), Base: name("prod"), Node: "node1", Status: domain.BranchReady, Owner: "user:alice@example.com", OwnerTeam: "payments", CreatedAt: e.now})
	_ = e.store.PutBranch(ctx, domain.Branch{Name: name("b-ci"), Base: name("prod"), Node: "node1", Status: domain.BranchReady, Owner: "token:ci1", CreatedAt: e.now})

	// 1. ユーザー個別上限 7 GiB -> alice 7 GiB で超過、bob(payments) はチーム上限 15 GiB に対して 11 GiB なので作成可
	e.limits(dbbranch.Limits{Disk: domain.DiskLimits{
		UserBytes: 7 << 30,
		TeamBytes: 15 << 30,
	}})
	if _, err := e.svc.CreateBranch(ctx, dbbranch.CreateBranchRequest{
		Name: name("b-alice-2"), Base: name("prod"), Owner: "user:alice@example.com", OwnerTeam: "payments",
	}, nil); !errors.Is(err, domain.ErrDiskQuotaExceeded) {
		t.Fatalf("alice over user limit: err = %v, want ErrDiskQuotaExceeded", err)
	}
	if _, err := e.svc.CreateBranch(ctx, dbbranch.CreateBranchRequest{
		Name: name("b-bob"), Base: name("prod"), Owner: "user:bob@example.com", OwnerTeam: "payments",
	}, nil); err != nil {
		t.Fatalf("bob under team limit should succeed: %v", err)
	}
	saved, err := e.store.GetBranch(ctx, name("b-bob"))
	if err != nil || saved.OwnerTeam != "payments" {
		t.Fatalf("saved OwnerTeam = %q, err = %v", saved.OwnerTeam, err)
	}

	// 2. チーム上限 11 GiB -> alice(7) + ci(4) = 11 GiB で payments の他メンバー carol も拒否される
	e.limits(dbbranch.Limits{Disk: domain.DiskLimits{
		UserBytes: 20 << 30,
		TeamBytes: 11 << 30,
	}})
	if _, err := e.svc.CreateBranch(ctx, dbbranch.CreateBranchRequest{
		Name: name("b-carol"), Base: name("prod"), Owner: "user:carol@example.com", OwnerTeam: "payments",
	}, nil); !errors.Is(err, domain.ErrDiskQuotaExceeded) {
		t.Fatalf("carol over team limit: err = %v, want ErrDiskQuotaExceeded", err)
	}
	// 別チーム core は影響を受けない
	if _, err := e.svc.CreateBranch(ctx, dbbranch.CreateBranchRequest{
		Name: name("b-dave"), Base: name("prod"), Owner: "user:dave@example.com", OwnerTeam: "core",
	}, nil); err != nil {
		t.Fatalf("dave in other team should succeed: %v", err)
	}
}

func TestForkBranchとCreateCheckpoint_1ブランチ上限超過を拒否し80パーセントで警告を返す(t *testing.T) {
	e := newEnv(t)
	e.withBase(t)
	e.svc.Lineage = &setPropsRecorder{}
	var used uint64 = 4 << 30 // 80% of 5 GiB
	e.svc.CachedUsage = func() (map[string]domain.Usage, map[string]domain.Usage, map[string]time.Time, time.Time) {
		return map[string]domain.Usage{
			"b1": {Used: used, Written: used},
		}, nil, nil, e.now
	}
	_ = e.store.PutBranch(ctx, domain.Branch{Name: name("b1"), Base: name("prod"), Node: "node1", Status: domain.BranchReady, Owner: "user:alice@example.com", OwnerTeam: "payments", CreatedAt: e.now})

	e.limits(dbbranch.Limits{Disk: domain.DiskLimits{
		BranchBytes: 5 << 30,
		WarnPercent: 80,
	}})
	warnings, err := e.svc.CheckDiskQuota(ctx, "user:alice@example.com", "payments", "b1")
	if err != nil {
		t.Fatalf("at 80%% should not fail: %v", err)
	}
	if len(warnings) != 1 || warnings[0].Scope != "branch" || warnings[0].Status != domain.QuotaStatusWarning {
		t.Fatalf("warnings = %+v", warnings)
	}

	// 100% (5 GiB) -> CreateCheckpoint と ForkBranch を ErrDiskQuotaExceeded で断る
	used = 5 << 30
	if _, err := e.svc.CreateCheckpoint(ctx, name("b1"), "cp1"); !errors.Is(err, domain.ErrDiskQuotaExceeded) {
		t.Fatalf("CreateCheckpoint over limit: err = %v, want ErrDiskQuotaExceeded", err)
	}
	if err := e.svc.ValidateFork(ctx, dbbranch.ForkBranchRequest{Source: name("b1"), Name: name("b1-fork"), Owner: "user:alice@example.com", OwnerTeam: "payments"}); !errors.Is(err, domain.ErrDiskQuotaExceeded) {
		t.Fatalf("ValidateFork over limit: err = %v, want ErrDiskQuotaExceeded", err)
	}
}

func TestCheckDiskQuotaとUsageReport_ユーザーとチームの警告やエラー経路を網羅する(t *testing.T) {
	e := newEnv(t)
	e.withBase(t)
	e.svc.CachedUsage = func() (map[string]domain.Usage, map[string]domain.Usage, map[string]time.Time, time.Time) {
		return map[string]domain.Usage{
			"b1": {Used: 900 << 20, Written: 900 << 20},
		}, map[string]domain.Usage{
			"prod": {Used: 2 << 30, Written: 2 << 30},
		}, nil, e.now
	}
	_ = e.store.PutBranch(ctx, domain.Branch{Name: name("b1"), Base: name("prod"), Node: "node1", Status: domain.BranchReady, Owner: "user:alice@example.com", OwnerTeam: "payments", CreatedAt: e.now})

	// 80% of 1 GiB (1024 MiB) -> 900 MiB is ~87.9% warning for both user and team
	e.limits(dbbranch.Limits{Disk: domain.DiskLimits{
		UserBytes: 1 << 30,
		TeamBytes: 1 << 30,
	}})
	warnings, err := e.svc.CheckDiskQuota(ctx, "user:alice@example.com", "payments", "")
	if err != nil {
		t.Fatalf("warnings should not fail: %v", err)
	}
	if len(warnings) != 2 {
		t.Fatalf("want 2 warnings (user+team), got %+v", warnings)
	}

	// PlaceBranch also rejects when user quota exceeded (using MiB formatting)
	e.limits(dbbranch.Limits{Disk: domain.DiskLimits{
		UserOverrides: map[string]uint64{"user:alice@example.com": 500 << 20},
	}})
	if _, err := e.svc.PlaceBranch(ctx, dbbranch.CreateBranchRequest{Name: name("b2"), Base: name("prod"), Owner: "user:alice@example.com"}); !errors.Is(err, domain.ErrDiskQuotaExceeded) {
		t.Fatalf("PlaceBranch err = %v, want ErrDiskQuotaExceeded", err)
	}

	// UsageReport returns cached base & branch data
	rep, err := e.svc.UsageReport(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Branches) != 1 || len(rep.Bases) != 1 || rep.Bases[0].TotalBytes != 2<<30 {
		t.Fatalf("rep = %+v", rep)
	}

	// checkBranchQuota skips when BranchBytes==0 or branch not found, and works with Nodes store
	e.limits(dbbranch.Limits{Disk: domain.DiskLimits{UserBytes: 10 << 30}})
	if _, err := e.svc.CheckDiskQuota(ctx, "user:alice@example.com", "", "missing-branch"); err != nil {
		t.Fatalf("CheckDiskQuota with BranchBytes=0: %v", err)
	}
	e.limits(dbbranch.Limits{Disk: domain.DiskLimits{BranchBytes: 10 << 30}})
	if _, err := e.svc.CheckDiskQuota(ctx, "", "", "missing-branch"); err != nil {
		t.Fatalf("CheckDiskQuota missing branch: %v", err)
	}
	// Cluster nodes error propagation
	e.svc.Nodes = errNodeStore{err: errors.New("nodes unavailable")}
	if _, err := e.svc.UsageReport(ctx); err == nil {
		t.Fatal("UsageReport should propagate ListNodes error")
	}
}

type errNodeStore struct{ err error }

func (e errNodeStore) PutNode(context.Context, domain.Node) error { return e.err }
func (e errNodeStore) ListNodes(context.Context) ([]domain.Node, error) {
	return nil, e.err
}
func (e errNodeStore) DeleteNode(context.Context, string) error { return e.err }



