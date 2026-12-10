package dbbranch_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/usecase/dbbranch"
)

// engineWithProps makes the test's registry say mysql wants the given ZFS properties.
func engineWithProps(t *testing.T, props map[string]string) {
	t.Helper()
	old := domain.DefaultRuntimes
	reg := domain.NewRuntimeRegistry()
	if err := reg.Register(domain.EngineSpec{Engine: domain.MySQL, ZFSProps: props}); err != nil {
		t.Fatal(err)
	}
	domain.DefaultRuntimes = reg
	t.Cleanup(func() { domain.DefaultRuntimes = old })
}

func TestCreateBase_エンジンの推奨ZFSプロパティのうち親と違うものだけをデータセットに設定する(t *testing.T) {
	engineWithProps(t, map[string]string{"recordsize": "128K", "compression": "lz4", "atime": "off"})
	e := newEnv(t)
	e.withBase(t)

	want := map[string]string{"recordsize": "128K"} // compression and atime are what the parent already has
	if got := e.storage.props["tank/db-branch/bases/prod"]; !reflect.DeepEqual(got, want) {
		t.Errorf("props = %v, want %v", got, want)
	}
}

func TestCreateBase_組み込みエンジンの推奨値は親と同じなので何も設定せず継承する(t *testing.T) {
	e := newEnv(t)
	e.withBase(t)
	if got := e.storage.props["tank/db-branch/bases/prod"]; len(got) != 0 {
		t.Errorf("props = %v, want none (inherited from the parent)", got)
	}
}

// setPropsRecorder is the part of CheckpointStorage that receiving a copy needs.
type setPropsRecorder struct {
	domain.CheckpointStorage
	sets map[string]map[string]string
	err  error
}

func (r *setPropsRecorder) SetProps(_ context.Context, target string, props map[string]string) error {
	if r.sets == nil {
		r.sets = map[string]map[string]string{}
	}
	r.sets[target] = props
	return r.err
}

func TestReplicate_受信したコピーにもエンジンの推奨ZFSプロパティを設定する(t *testing.T) {
	engineWithProps(t, map[string]string{"recordsize": "128K"})
	p := newPair(t)
	rec := &setPropsRecorder{}
	p.replica.svc.Lineage = rec
	p.withBase(t)

	if err := p.replica.svc.Replicate(ctx); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"recordsize": "128K"}
	if got := rec.sets["tank/db-branch/replicas/prod"]; !reflect.DeepEqual(got, want) {
		t.Errorf("props set on the received copy = %v, want %v", got, want)
	}
	if len(rec.sets) != 1 {
		t.Errorf("props set on %v", rec.sets)
	}
}

func TestReplicate_組み込みエンジンや履歴を持たない保管先では何も設定しない(t *testing.T) {
	p := newPair(t)
	rec := &setPropsRecorder{}
	p.replica.svc.Lineage = rec
	p.withBase(t)
	if err := p.replica.svc.Replicate(ctx); err != nil {
		t.Fatal(err)
	}
	if len(rec.sets) != 0 {
		t.Errorf("props set for a built-in engine: %v", rec.sets)
	}

	engineWithProps(t, map[string]string{"recordsize": "128K"})
	q := newPair(t) // no Lineage: storage without ZFS properties to set
	q.withBase(t)
	if err := q.replica.svc.Replicate(ctx); err != nil {
		t.Errorf("Replicate without Lineage = %v", err)
	}
}

func TestReplicate_プロパティを設定できなければ失敗を返す(t *testing.T) {
	engineWithProps(t, map[string]string{"recordsize": "128K"})
	p := newPair(t)
	p.replica.svc.Lineage = &setPropsRecorder{err: errors.New("zfs set failed")}
	p.withBase(t)
	if err := p.replica.svc.Replicate(ctx); err == nil || !strings.Contains(err.Error(), "zfs set failed") {
		t.Errorf("Replicate = %v", err)
	}
}

func TestReplicate_プロパティを設定できなかったコピーは公開せず次の回で設定してから公開する(t *testing.T) {
	engineWithProps(t, map[string]string{"recordsize": "128K"})
	p := newPair(t)
	rec := &setPropsRecorder{err: errors.New("zfs set failed")}
	p.replica.svc.Lineage = rec
	base := p.withBase(t)
	snap := base.Snapshots[0].Name

	if err := p.replica.svc.Replicate(ctx); err == nil {
		t.Fatal("Replicate succeeded")
	}
	got, _ := p.origin.store.GetBase(ctx, name("prod"))
	if got.HasReplica(snap, "node2") {
		t.Error("a copy without the engine's properties was published as a replica")
	}

	rec.err = nil
	if err := p.replica.svc.Replicate(ctx); err != nil {
		t.Fatalf("second Replicate = %v", err)
	}
	want := map[string]string{"recordsize": "128K"}
	got, _ = p.origin.store.GetBase(ctx, name("prod"))
	if !reflect.DeepEqual(rec.sets["tank/db-branch/replicas/prod"], want) || !got.HasReplica(snap, "node2") {
		t.Errorf("after the retry: props %v, published %v", rec.sets["tank/db-branch/replicas/prod"], got.HasReplica(snap, "node2"))
	}
}

func TestReplicate_差分の受信のあともプロパティを確かめてから公開する(t *testing.T) {
	p := newPair(t)
	rec := &setPropsRecorder{}
	p.replica.svc.Lineage = rec
	p.withBase(t)
	if err := p.replica.svc.Replicate(ctx); err != nil {
		t.Fatal(err)
	}
	s2 := p.snapshot(t)
	p.syncOriginSnaps(t)
	engineWithProps(t, map[string]string{"recordsize": "128K"})

	if err := p.replica.svc.Replicate(ctx); err != nil { // receives s2 only: an increment
		t.Fatal(err)
	}
	want := map[string]string{"recordsize": "128K"}
	got, _ := p.origin.store.GetBase(ctx, name("prod"))
	if !reflect.DeepEqual(rec.sets["tank/db-branch/replicas/prod"], want) || !got.HasReplica(s2, "node2") {
		t.Errorf("props after an incremental receive: %v, published %v", rec.sets, got.HasReplica(s2, "node2"))
	}
}

// A zfs clone takes the properties of its new parent, not of its origin, so
// each branch dataset gets the engine's own.

func TestCreateBranch_クローンにもエンジンの推奨ZFSプロパティを設定する(t *testing.T) {
	engineWithProps(t, map[string]string{"recordsize": "128K", "compression": "lz4"})
	z := newZEnv(t)
	z.withBase(t)
	if _, err := z.svc.CreateBranch(ctx, dbbranch.CreateBranchRequest{Name: name("x"), Base: name("prod")}, nil); err != nil {
		t.Fatal(err)
	}

	if !z.j.has("zfs set recordsize=128K " + live) {
		t.Errorf("the branch dataset did not get its recordsize: %q", z.j.entries)
	}
	for _, e := range z.j.entries {
		if strings.Contains(e, "compression") {
			t.Errorf("compression is what the parent already has, yet: %q", e)
		}
	}
	if props, _ := z.sim.Props(ctx, live); props["recordsize"] != "128K" {
		t.Errorf("recordsize of the branch dataset = %q, want 128K", props["recordsize"])
	}
}

func TestCreateBranch_組み込みエンジンのクローンには何も設定しない(t *testing.T) {
	z := newZEnv(t)
	z.branch(t)
	if props, _ := z.sim.Props(ctx, live); props["recordsize"] != "" {
		t.Errorf("props = %v", props)
	}
}

func TestCreateBranch_プロパティを設定できなければブランチを作らない(t *testing.T) {
	engineWithProps(t, map[string]string{"recordsize": "128K"})
	e := newEnv(t)
	e.withBase(t)
	e.svc.Lineage = &setPropsRecorder{err: errors.New("zfs set failed")}

	_, err := e.svc.CreateBranch(ctx, dbbranch.CreateBranchRequest{Name: name("x"), Base: name("prod")}, nil)
	if err == nil || !strings.Contains(err.Error(), "zfs set failed") {
		t.Errorf("CreateBranch = %v", err)
	}
}

func TestRestoreCheckpoint_復元したラインにもエンジンの推奨ZFSプロパティを設定する(t *testing.T) {
	engineWithProps(t, map[string]string{"recordsize": "128K"})
	z := newZEnv(t)
	z.branch(t)
	z.checkpoint(t, "c1")
	z.sim.write(live, "v1")

	if _, err := z.svc.RestoreCheckpoint(ctx, name_("x"), "c1", nil); err != nil {
		t.Fatal(err)
	}
	props, err := z.sim.Props(ctx, live)
	if err != nil {
		t.Fatal(err)
	}
	if props["recordsize"] != "128K" {
		t.Errorf("recordsize of the restored live dataset = %q, want 128K (props %v)", props["recordsize"], props)
	}
}

func TestReplicate_プロパティが欠けた最新のコピーは次の回で設定し直す(t *testing.T) {
	p := newPair(t)
	rec := &setPropsRecorder{}
	p.replica.svc.Lineage = rec
	p.withBase(t)
	if err := p.replica.svc.Replicate(ctx); err != nil { // copied while the engine asked for nothing special
		t.Fatal(err)
	}
	if len(rec.sets) != 0 {
		t.Fatalf("props set early: %v", rec.sets)
	}

	engineWithProps(t, map[string]string{"recordsize": "128K"}) // e.g. the copy lost its properties in a crash
	if err := p.replica.svc.Replicate(ctx); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"recordsize": "128K"}
	if got := rec.sets["tank/db-branch/replicas/prod"]; !reflect.DeepEqual(got, want) {
		t.Errorf("props set on the up-to-date copy = %v, want %v", got, want)
	}
}

func newPGZEnv(t *testing.T) *zenv {
	t.Helper()
	z := newZEnv(t)
	z.svc.Servers[domain.Postgres] = crashServer{z.server, z.crash}
	z.svc.Runtimes = fakeRuntimes{installed: map[domain.RuntimeRef]bool{mysql84: true, pg18: true}}
	if err := z.svc.Init(ctx); err != nil {
		t.Fatal(err)
	}
	z.j.entries = nil
	return z
}

func TestCreateBase_PostgreSQLはrecordsize8Kでベースを作る(t *testing.T) {
	z := newPGZEnv(t)
	if _, err := z.svc.CreateBase(ctx, dbbranch.CreateBaseRequest{Name: name("pgnew"), Runtime: pg18}, nil); err != nil {
		t.Fatal(err)
	}
	got, err := z.sim.DatasetProperty(ctx, "tank/db-branch/bases/pgnew", "recordsize")
	if err != nil || got != "8K" {
		t.Errorf("new pg base recordsize = %q (%v), want 8K", got, err)
	}

	if _, err := z.svc.CreateBase(ctx, dbbranch.CreateBaseRequest{Name: name("mynew"), Runtime: mysql84}, nil); err != nil {
		t.Fatal(err)
	}
	gotMy, err := z.sim.DatasetProperty(ctx, "tank/db-branch/bases/mynew", "recordsize")
	if err != nil || gotMy != "16K" {
		t.Errorf("new mysql base recordsize = %q (%v), want 16K", gotMy, err)
	}
}

func TestCreateBranch_PostgreSQLは元のベースのrecordsizeに従い既存16Kベースからは16Kのままになる(t *testing.T) {
	z := newPGZEnv(t)
	// New 8K PG base -> branch gets 8K.
	if _, err := z.svc.CreateBase(ctx, dbbranch.CreateBaseRequest{Name: name("pg8k"), Runtime: pg18}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := z.svc.CreateBranch(ctx, dbbranch.CreateBranchRequest{Name: name("b8k"), Base: name("pg8k")}, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := z.sim.DatasetProperty(ctx, "tank/db-branch/branches/b8k", "recordsize"); got != "8K" {
		t.Errorf("branch from 8K base recordsize = %q, want 8K", got)
	}

	// Pre-existing 16K PG base (inherited from tank/db-branch) -> branch stays 16K.
	if err := z.sim.Create(ctx, "tank/db-branch/bases/pg16k", nil); err != nil {
		t.Fatal(err)
	}
	if err := z.sim.Snapshot(ctx, domain.Snapshot{Dataset: "tank/db-branch/bases/pg16k", Name: "s1"}); err != nil {
		t.Fatal(err)
	}
	if err := z.store.PutBase(ctx, domain.Base{
		Name: name("pg16k"), Runtime: pg18, Status: domain.BaseReady, Node: "node1",
		Snapshots: []domain.BaseSnapshot{{Name: "s1"}},
	}); err != nil {
		t.Fatal(err)
	}
	z.j.entries = nil

	if _, err := z.svc.CreateBranch(ctx, dbbranch.CreateBranchRequest{Name: name("b16k"), Base: name("pg16k")}, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := z.sim.DatasetProperty(ctx, "tank/db-branch/branches/b16k", "recordsize"); got != "16K" {
		t.Errorf("branch from existing 16K base recordsize = %q, want 16K", got)
	}
	if z.j.has("zfs set recordsize=8K tank/db-branch/branches/b16k") {
		t.Errorf("existing 16K base branch must not be forced to 8K: %q", z.j.entries)
	}
}

func TestForkBranch_PostgreSQLは親ブランチのrecordsizeに従う(t *testing.T) {
	z := newPGZEnv(t)
	if _, err := z.svc.CreateBase(ctx, dbbranch.CreateBaseRequest{Name: name("pg8k"), Runtime: pg18}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := z.svc.CreateBranch(ctx, dbbranch.CreateBranchRequest{Name: name("p8k"), Base: name("pg8k")}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := z.svc.ForkBranch(ctx, dbbranch.ForkBranchRequest{Source: name("p8k"), Name: name("c8k")}, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := z.sim.DatasetProperty(ctx, "tank/db-branch/branches/c8k", "recordsize"); got != "8K" {
		t.Errorf("fork from 8K branch recordsize = %q, want 8K", got)
	}

	// Pre-existing 16K PG branch -> forked child stays 16K.
	if err := z.sim.Create(ctx, "tank/db-branch/branches/p16k", nil); err != nil {
		t.Fatal(err)
	}
	if err := z.sim.Snapshot(ctx, domain.Snapshot{Dataset: "tank/db-branch/branches/p16k", Name: dbbranch.ResetSnapshot}); err != nil {
		t.Fatal(err)
	}
	if err := z.store.PutBranch(ctx, domain.Branch{
		Name: name("p16k"), Base: name("pg8k"), Snapshot: "s1", Runtime: pg18, Status: domain.BranchReady, Node: "node1", Port: 40005,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := z.svc.ForkBranch(ctx, dbbranch.ForkBranchRequest{Source: name("p16k"), Name: name("c16k")}, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := z.sim.DatasetProperty(ctx, "tank/db-branch/branches/c16k", "recordsize"); got != "16K" {
		t.Errorf("fork from 16K branch recordsize = %q, want 16K", got)
	}
}

func TestRestoreCheckpoint_PostgreSQLは元のラインのrecordsizeに従う(t *testing.T) {
	t.Run("既存16Kラインの復元は16Kのまま", func(t *testing.T) {
		z := newPGZEnv(t)
		if err := z.sim.Create(ctx, live, nil); err != nil {
			t.Fatal(err)
		}
		if err := z.store.PutBranch(ctx, domain.Branch{
			Name: name("x"), Base: name("pg16k"), Snapshot: "s1", Runtime: pg18, Status: domain.BranchReady, Node: "node1", Port: 40005,
		}); err != nil {
			t.Fatal(err)
		}
		z.checkpoint(t, "c1")
		z.sim.write(live, "v1")

		if _, err := z.svc.RestoreCheckpoint(ctx, name_("x"), "c1", nil); err != nil {
			t.Fatal(err)
		}
		if got, _ := z.sim.DatasetProperty(ctx, live, "recordsize"); got != "16K" {
			t.Errorf("restored 16K line recordsize = %q, want 16K", got)
		}
	})

	t.Run("新規8Kラインの復元は8Kのまま", func(t *testing.T) {
		z := newPGZEnv(t)
		if _, err := z.svc.CreateBase(ctx, dbbranch.CreateBaseRequest{Name: name("pg8k"), Runtime: pg18}, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := z.svc.CreateBranch(ctx, dbbranch.CreateBranchRequest{Name: name("x"), Base: name("pg8k")}, nil); err != nil {
			t.Fatal(err)
		}
		z.checkpoint(t, "c1")
		z.sim.write(live, "v1")

		if _, err := z.svc.RestoreCheckpoint(ctx, name_("x"), "c1", nil); err != nil {
			t.Fatal(err)
		}
		if got, _ := z.sim.DatasetProperty(ctx, live, "recordsize"); got != "8K" {
			t.Errorf("restored 8K line recordsize = %q, want 8K", got)
		}
	})
}

type propReaderStorage struct {
	domain.Storage
	prop     string
	err      error
	datasets []string
}

func (p *propReaderStorage) DatasetProperty(_ context.Context, dataset, _ string) (string, error) {
	p.datasets = append(p.datasets, dataset)
	return p.prop, p.err
}

func TestReplicate_PostgreSQLの既存16Kレプリカは16Kのまま維持し8Kレプリカは8Kになる(t *testing.T) {
	p := newPair(t)
	rec := &setPropsRecorder{}
	pr := &propReaderStorage{Storage: p.replica.storage, prop: "16K"}
	p.replica.svc.Lineage = rec
	p.replica.svc.Storage = pr
	if err := p.origin.store.PutBase(ctx, domain.Base{
		Name: name("pg16k"), Runtime: pg18, Status: domain.BaseReady, Node: "node1",
		Snapshots: []domain.BaseSnapshot{{Name: "s1"}},
	}); err != nil {
		t.Fatal(err)
	}

	if err := p.replica.svc.Replicate(ctx); err != nil {
		t.Fatal(err)
	}
	if got := rec.sets["tank/db-branch/replicas/pg16k"]; len(got) != 0 {
		t.Errorf("existing 16K replica must stay 16K without SetProps: %v", got)
	}
	if len(pr.datasets) != 1 || pr.datasets[0] != "tank/db-branch/replicas/pg16k" {
		t.Errorf("DatasetProperty datasets = %v, want [tank/db-branch/replicas/pg16k]", pr.datasets)
	}

	// New 8K base received via zfs send -R carries recordsize=8K (or empty property falls back to engineProps).
	for _, prop := range []string{"8K", ""} {
		rec.sets = nil
		pr := &propReaderStorage{Storage: p.replica.storage, prop: prop}
		p.replica.svc.Storage = pr
		if err := p.replica.svc.Replicate(ctx); err != nil {
			t.Fatal(err)
		}
		if got := rec.sets["tank/db-branch/replicas/pg16k"]["recordsize"]; got != "8K" {
			t.Errorf("prop=%q: replica recordsize = %q, want 8K", prop, got)
		}
		if len(pr.datasets) != 1 || pr.datasets[0] != "tank/db-branch/replicas/pg16k" {
			t.Errorf("prop=%q: DatasetProperty datasets = %v, want [tank/db-branch/replicas/pg16k]", prop, pr.datasets)
		}
	}
}

func TestCreateBranch_originのrecordsize取得に失敗したらエラーを返す(t *testing.T) {
	z := newPGZEnv(t)
	if _, err := z.svc.CreateBase(ctx, dbbranch.CreateBaseRequest{Name: name("pg8k"), Runtime: pg18}, nil); err != nil {
		t.Fatal(err)
	}
	z.sim.readFail = "DatasetProperty"
	if _, err := z.svc.CreateBranch(ctx, dbbranch.CreateBranchRequest{Name: name("b"), Base: name("pg8k")}, nil); err == nil {
		t.Fatal("CreateBranch succeeded despite DatasetProperty failure")
	}

	// Non-recordsize engine props do not query recordsize and still apply.
	engineWithProps(t, map[string]string{"logbias": "throughput"})
	z2 := newZEnv(t)
	z2.withBase(t)
	z2.sim.readFail = "DatasetProperty"
	if _, err := z2.svc.CreateBranch(ctx, dbbranch.CreateBranchRequest{Name: name("b2"), Base: name("prod")}, nil); err != nil {
		t.Fatalf("CreateBranch with non-recordsize prop = %v", err)
	}
	if !z2.j.has("zfs set logbias=throughput tank/db-branch/branches/b2") {
		t.Errorf("logbias not set: %q", z2.j.entries)
	}
}
