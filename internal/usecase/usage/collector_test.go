package usage_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/usecase/usage"
)

type fakeReader struct {
	data map[string]map[string]domain.Usage
	errs map[string]error
}

func (f *fakeReader) DetailedUsage(_ context.Context, parent string) (map[string]domain.Usage, error) {
	if err := f.errs[parent]; err != nil {
		return nil, err
	}
	out := map[string]domain.Usage{}
	for k, v := range f.data[parent] {
		out[k] = v
	}
	return out, nil
}

func TestCollector_ブランチとhistoryとベースとレプリカをキャッシュし毎リクエストで読まない(t *testing.T) {
	t0 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	now := t0
	r := &fakeReader{
		data: map[string]map[string]domain.Usage{
			"tank/db-branch/branches": {
				"b1": {Used: 300, Referenced: 1000, Written: 200, Snapshots: 100},
			},
			"tank/db-branch/history": {
				"b1": {Used: 50, Referenced: 500, Written: 10, Snapshots: 40},
			},
			"tank/db-branch/bases": {
				"prod": {Used: 5000, Referenced: 5000, Written: 4000, Snapshots: 1000},
			},
			"tank/db-branch/replicas": {
				"analytics": {Used: 2000, Referenced: 2000, Written: 2000, Snapshots: 0},
			},
		},
	}
	c := &usage.Collector{
		Pool:   "tank",
		Reader: r,
		Clock:  func() time.Time { return now },
	}
	if err := c.Collect(context.Background()); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	// Reader を壊してもキャッシュから読めることを確認
	r.errs = map[string]error{"tank/db-branch/branches": errors.New("should not read")}

	br, ba, _, ts := c.Snapshot()
	if !ts.Equal(t0) {
		t.Fatalf("CollectedAt = %v, want %v", ts, t0)
	}
	if br["b1"].Written != 200 || br["b1"].Snapshots != 150 || br["b1"].Used != 350 {
		t.Fatalf("branch b1 usage = %+v", br["b1"])
	}
	if ba["prod"].DiskBytes() != 5000 || ba["analytics"].DiskBytes() != 2000 {
		t.Fatalf("base usage = %+v", ba)
	}
}

func TestCollector_アクセス時刻の記録と整理と警告クールダウン(t *testing.T) {
	t0 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	c := &usage.Collector{Clock: func() time.Time { return t0 }}

	c.TouchAccess("b1", t0.Add(-5*time.Minute))
	c.TouchAccess("b1", t0)
	c.TouchAccess("b1", t0.Add(-10*time.Minute)) // 古い時刻で上書きされない
	c.TouchAccess("b2", t0)
	c.PruneAccess(map[string]bool{"b1": true})

	_, _, acc, _ := c.Snapshot()
	if len(acc) != 1 || !acc["b1"].Equal(t0) {
		t.Fatalf("access = %+v", acc)
	}

	w1 := []domain.QuotaWarning{
		{Scope: "user", Subject: "alice", Status: domain.QuotaStatusWarning, UsagePercent: 85},
	}
	rep := domain.UsageReport{Warnings: w1}
	if got := c.EvaluateNewWarnings(rep, t0, time.Hour); len(got) != 1 {
		t.Fatalf("first eval = %+v", got)
	}
	if got := c.EvaluateNewWarnings(rep, t0.Add(10*time.Minute), time.Hour); len(got) != 0 {
		t.Fatalf("cooldown eval = %+v, want 0", got)
	}
	// クールダウン後に再通知、ただし status が exceeded に上がったら即通知
	repEsc := domain.UsageReport{Warnings: []domain.QuotaWarning{
		{Scope: "user", Subject: "alice", Status: domain.QuotaStatusExceeded, UsagePercent: 102},
	}}
	if got := c.EvaluateNewWarnings(repEsc, t0.Add(11*time.Minute), time.Hour); len(got) != 1 {
		t.Fatalf("escalation eval = %+v", got)
	}
	// 状態が解消されて再び warning に戻ったら即通知
	if got := c.EvaluateNewWarnings(domain.UsageReport{}, t0.Add(12*time.Minute), time.Hour); len(got) != 0 {
		t.Fatalf("clear eval = %+v", got)
	}
	if got := c.EvaluateNewWarnings(rep, t0.Add(13*time.Minute), time.Hour); len(got) != 1 {
		t.Fatalf("re-trigger eval = %+v", got)
	}
}

func TestCollector_未設定時と収集失敗とBranchUsage取得を扱う(t *testing.T) {
	c := &usage.Collector{}
	if err := c.Collect(context.Background()); err != nil {
		t.Fatalf("Collect empty: %v", err)
	}
	c.TouchAccess("", time.Now())
	if _, ok := c.BranchUsage("missing"); ok {
		t.Fatal("missing branch should return false")
	}

	boom := errors.New("zfs down")
	c2 := &usage.Collector{
		Pool:   "tank",
		Reader: &fakeReader{errs: map[string]error{"tank/db-branch/branches": boom}},
	}
	if err := c2.Collect(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
	c3 := &usage.Collector{
		Pool: "tank",
		Reader: &fakeReader{data: map[string]map[string]domain.Usage{
			"tank/db-branch/branches": {"b1": {Used: 42, Written: 42}},
		}},
	}
	if err := c3.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	if u, ok := c3.BranchUsage("b1"); !ok || u.Written != 42 {
		t.Fatalf("BranchUsage = %+v, %v", u, ok)
	}
}

