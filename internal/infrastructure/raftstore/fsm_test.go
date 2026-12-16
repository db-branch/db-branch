package raftstore_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/raft"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/raftstore"
	"github.com/db-branch/db-branch/internal/usecase/auth"
	"github.com/db-branch/db-branch/internal/usecase/operation"
)

func name(s string) domain.Name { n, _ := domain.ParseName(s); return n }

func apply(t *testing.T, f *raftstore.FSM, c raftstore.Command) {
	t.Helper()
	data, err := c.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if res := f.Apply(&raft.Log{Data: data}); res != nil {
		if err, ok := res.(error); ok {
			t.Fatalf("apply %s: %v", c.Op, err)
		}
	}
}

func TestFSM_コマンドを適用した結果を読める(t *testing.T) {
	f := raftstore.NewFSM()
	b := domain.Base{Name: name("prod"), Status: domain.BaseReady}
	br := domain.Branch{Name: name("x"), Base: name("prod"), Status: domain.BranchReady, Password: "pw"}
	n := domain.Node{Name: "node1", Address: "192.0.2.10:7070", Checkpoints: true, LastSeen: time.Unix(100, 0).UTC()}
	apply(t, f, raftstore.PutBase(b))
	apply(t, f, raftstore.PutBranch(br))
	apply(t, f, raftstore.PutNode(n))

	st := f.State()
	if !reflect.DeepEqual(st.Bases["prod"], b) || !reflect.DeepEqual(st.Branches["x"], br) || !reflect.DeepEqual(st.Nodes["node1"], n) {
		t.Errorf("state = %+v", st)
	}

	apply(t, f, raftstore.DeleteBranch(name("x")))
	apply(t, f, raftstore.DeleteBase(name("prod")))
	apply(t, f, raftstore.DeleteNode("node1"))
	st = f.State()
	if len(st.Bases)+len(st.Branches)+len(st.Nodes) != 0 {
		t.Errorf("after deletes = %+v", st)
	}
}

func TestFSM_参加用の秘密値のハッシュを保持する(t *testing.T) {
	f := raftstore.NewFSM()
	apply(t, f, raftstore.SetJoinSecret("hash-1"))
	if f.State().JoinSecretHash != "hash-1" {
		t.Errorf("hash = %q", f.State().JoinSecretHash)
	}
}

func TestFSM_スナップショットから同じ状態を復元する(t *testing.T) {
	f := raftstore.NewFSM()
	apply(t, f, raftstore.PutBase(domain.Base{Name: name("prod"), Snapshots: []domain.BaseSnapshot{{Name: "s1"}}}))
	apply(t, f, raftstore.PutNode(domain.Node{Name: "n1"}))

	snap, err := f.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := snap.Persist(&sink{Buffer: &buf}); err != nil {
		t.Fatal(err)
	}
	snap.Release()

	g := raftstore.NewFSM()
	if err := g.Restore(io.NopCloser(&buf)); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(f.State(), g.State()) {
		t.Errorf("restored %+v, want %+v", g.State(), f.State())
	}
}

func TestFSM_壊れたコマンドやスナップショットはエラーにする(t *testing.T) {
	f := raftstore.NewFSM()
	if res := f.Apply(&raft.Log{Data: []byte("{")}); res == nil {
		t.Error("broken command: want error")
	}
	if res := f.Apply(&raft.Log{Data: []byte(`{"op":"launch_missiles"}`)}); res == nil {
		t.Error("unknown op: want error")
	}
	if err := f.Restore(io.NopCloser(bytes.NewBufferString("{"))); err == nil {
		t.Error("broken snapshot: want error")
	}
}

type sink struct {
	*bytes.Buffer
	cancelled bool
}

func (s *sink) ID() string    { return "test" }
func (s *sink) Cancel() error { s.cancelled = true; return nil }
func (s *sink) Close() error  { return nil }

type failingSink struct{ sink }

func (f *failingSink) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestFSM_スナップショットを書けなければ中止する(t *testing.T) {
	f := raftstore.NewFSM()
	snap, _ := f.Snapshot()
	s := &failingSink{sink: sink{Buffer: &bytes.Buffer{}}}
	if err := snap.Persist(s); err == nil || !s.cancelled {
		t.Errorf("err = %v cancelled = %v", err, s.cancelled)
	}
}

func TestFSM_終わったオペレーションは新しいものだけ残す(t *testing.T) {
	f := raftstore.NewFSM()
	for i := 1; i <= operation.Keep+3; i++ {
		apply(t, f, raftstore.PutOperation(operation.Operation{ID: fmt.Sprint("op", i), State: operation.Succeeded, Seq: uint64(i)}))
	}
	if n := len(f.State().Operations); n != operation.Keep {
		t.Errorf("kept %d", n)
	}
}

func TestFSM_オペレーションのない古いスナップショットも復元できる(t *testing.T) {
	f := raftstore.NewFSM()
	if err := f.Restore(io.NopCloser(bytes.NewBufferString(`{"bases":{},"branches":{},"nodes":{}}`))); err != nil {
		t.Fatal(err)
	}
	apply(t, f, raftstore.PutOperation(operation.Operation{ID: "op1"}))
}

func TestFSM_中身の欠けたコマンドは落ちずにエラーにする(t *testing.T) {
	f := raftstore.NewFSM()
	for _, op := range []string{"insert_base", "put_base", "insert_branch", "put_branch", "put_node", "put_operation", "set_admin", "add_replica", "put_route_user", "put_module", "delete_module", "put_token", "set_base_refresh", "record_base_refresh_run"} {
		res := f.Apply(&raft.Log{Data: []byte(`{"op":"` + op + `"}`)})
		if _, ok := res.(error); !ok {
			t.Errorf("%s without data: got %v", op, res)
		}
	}
}

func TestDecodeCommand_知らないフィールドも元のバイト列のまま書き込む(t *testing.T) {
	in := []byte(`{"op":"put_node","node":{"name":"n1"},"future":{"x":1}}`)
	c, err := raftstore.DecodeCommand(in)
	if err != nil || c.Op != "put_node" || c.Node.Name != "n1" {
		t.Fatalf("decode: %+v %v", c, err)
	}
	out, _ := c.Encode()
	if string(out) != string(in) {
		t.Errorf("encoded %s", out)
	}
	if _, err := raftstore.DecodeCommand([]byte("{")); err == nil {
		t.Error("broken: want error")
	}
}

func TestFSM_レプリカはadd_replicaでだけ変わりput_baseでは消えない(t *testing.T) {
	f := raftstore.NewFSM()
	apply(t, f, raftstore.PutBase(domain.Base{Name: name("p"), Node: "n1", Snapshots: []domain.BaseSnapshot{{Name: "s1"}}}))
	apply(t, f, raftstore.AddReplica(name("p"), "s1", "n2"))
	apply(t, f, raftstore.AddReplica(name("p"), "s1", "n2"))
	stale := domain.Base{Name: name("p"), Node: "n1", Status: domain.BaseReady, Replicas: map[string][]string{"s1": {"bogus"}}}
	apply(t, f, raftstore.PutBase(stale))
	b := f.State().Bases["p"]
	if b.Status != domain.BaseReady || len(b.Replicas["s1"]) != 1 || b.Replicas["s1"][0] != "n2" {
		t.Errorf("base = %+v", b)
	}
	if res := f.Apply(&raft.Log{Data: mustEncode(raftstore.AddReplica(name("gone"), "s1", "n2"))}); res == nil {
		t.Error("replica of a missing base: want error")
	}
	// State() hands out copies.
	f.State().Bases["p"].Replicas["s1"][0] = "mutated"
	if f.State().Bases["p"].Replicas["s1"][0] != "n2" {
		t.Error("State shares replica slices")
	}
}

func mustEncode(c raftstore.Command) []byte { b, _ := c.Encode(); return b }

func TestProtocol_すべてのコマンドに必要な版があり最新の版を超えない(t *testing.T) {
	for _, op := range []string{"put_base", "delete_base", "put_branch", "delete_branch", "put_node", "delete_node",
		"set_join_secret", "insert_base", "insert_branch", "put_operation", "set_admin", "init_admin", "add_replica",
		"add_runtime", "remove_runtime", "put_route_user", "delete_route_user", "put_module", "delete_module", "put_settings", "put_token", "delete_token",
		"put_module_data", "delete_module_data", "start_trial", "set_base_refresh", "record_base_refresh_run", "clear_base_refresh", "set_base_replica_nodes", "remove_replica", "set_base_anonymous", "init_service_ids", "init_cluster_id", "migrate_branch_owner", "revoke_session", "insert_user", "put_user", "delete_user"} {
		n := raftstore.Command{Op: op}.Needs()
		if n < 1 || n > raftstore.Protocol {
			t.Errorf("%s needs %d", op, n)
		}
	}
}

func TestFSM_更新スケジュールは別のコマンドで保存され最後の実行を保つ(t *testing.T) {
	f := raftstore.NewFSM()
	r := domain.BaseRefresh{Base: name("p"), Every: 2 * time.Hour, Source: domain.RefreshSource{Host: "h", Databases: []string{"a"}}}
	apply(t, f, raftstore.SetBaseRefresh(r))
	run := domain.RefreshRun{OK: true, FinishedAt: time.Unix(10, 0).UTC()}
	apply(t, f, raftstore.RecordBaseRefreshRun(name("p"), run))
	r.Every = 3 * time.Hour
	apply(t, f, raftstore.SetBaseRefresh(r))
	got := f.State().BaseRefreshes["p"]
	if got.Every != 3*time.Hour || got.LastRun == nil || !got.LastRun.OK {
		t.Errorf("refresh = %+v", got)
	}
	// State() hands out copies.
	f.State().BaseRefreshes["p"].Source.Databases[0] = "mutated"
	f.State().BaseRefreshes["p"].LastRun.OK = false
	if again := f.State().BaseRefreshes["p"]; again.Source.Databases[0] != "a" || !again.LastRun.OK {
		t.Error("State shares refresh data")
	}
	// A schedule survives a snapshot, and a missing one cannot get a run.
	snap, _ := f.Snapshot()
	var buf bytes.Buffer
	_ = snap.Persist(&sink{Buffer: &buf})
	g := raftstore.NewFSM()
	if err := g.Restore(io.NopCloser(&buf)); err != nil || g.State().BaseRefreshes["p"].Every != 3*time.Hour {
		t.Errorf("restore: %v %+v", err, g.State().BaseRefreshes)
	}
	if res := f.Apply(&raft.Log{Data: mustEncode(raftstore.RecordBaseRefreshRun(name("gone"), run))}); res == nil {
		t.Error("run of a missing schedule: want error")
	}
	apply(t, f, raftstore.ClearBaseRefresh(name("p")))
	if len(f.State().BaseRefreshes) != 0 {
		t.Error("not cleared")
	}
}

func TestFSM_ベースを消すと更新スケジュールも消える(t *testing.T) {
	f := raftstore.NewFSM()
	apply(t, f, raftstore.PutBase(domain.Base{Name: name("p")}))
	apply(t, f, raftstore.SetBaseRefresh(domain.BaseRefresh{Base: name("p")}))
	apply(t, f, raftstore.DeleteBase(name("p")))
	if len(f.State().BaseRefreshes) != 0 {
		t.Error("schedule outlived its base")
	}
}

func TestFSM_ロールアウトは一つずつ走り_進み具合を記録して_終える(t *testing.T) {
	f := raftstore.NewFSM()
	at := time.Unix(10, 0).UTC()
	r := domain.NewRollout("r1", "1.1.0", []string{"b", "a"}, map[string]string{"a": "1.0.0", "b": "1.0.0"}, at)
	apply(t, f, raftstore.StartRollout(r))
	if res := f.Apply(&raft.Log{Data: mustEncode(raftstore.StartRollout(r))}); res == nil {
		t.Error("a second rollout must not start while one runs")
	}
	apply(t, f, raftstore.RecordRollout(domain.RolloutEvent{Rollout: "r1", Node: "b", State: domain.NodeUpdating, At: at}))
	if got := f.State().Rollout; got == nil || got.Nodes["b"].State != domain.NodeUpdating {
		t.Fatalf("rollout = %+v", got)
	}
	// The copy handed out does not alias the state.
	f.State().Rollout.Nodes["b"] = domain.NodeUpdate{State: domain.NodeDone}
	if f.State().Rollout.Nodes["b"].State != domain.NodeUpdating {
		t.Error("State shares the rollout's map")
	}
	// The stored rollout does not alias the command's.
	r.Nodes["a"] = domain.NodeUpdate{State: domain.NodeDone}
	if f.State().Rollout.Nodes["a"].State != domain.NodePending {
		t.Error("state shares the command's map")
	}
	if res := f.Apply(&raft.Log{Data: mustEncode(raftstore.RecordRollout(domain.RolloutEvent{Rollout: "old", Node: "b", State: domain.NodeDone}))}); res == nil {
		t.Error("an event for another rollout must fail")
	}
	apply(t, f, raftstore.RecordRollout(domain.RolloutEvent{Rollout: "r1", Status: domain.RolloutCanceled, At: at, Error: "stopped"}))
	if f.State().Rollout.Status != domain.RolloutCanceled {
		t.Errorf("rollout = %+v", f.State().Rollout)
	}
	if res := f.Apply(&raft.Log{Data: mustEncode(raftstore.RecordRollout(domain.RolloutEvent{Rollout: "r1", Status: domain.RolloutDone}))}); res == nil {
		t.Error("ending twice must fail")
	}
	apply(t, f, raftstore.StartRollout(domain.NewRollout("r2", "1.2.0", []string{"a"}, map[string]string{"a": "1.0.0"}, at)))
	var buf bytes.Buffer
	snap, _ := f.Snapshot()
	_ = snap.Persist(&sink{Buffer: &buf})
	g := raftstore.NewFSM()
	if err := g.Restore(io.NopCloser(&buf)); err != nil || g.State().Rollout == nil || g.State().Rollout.ID != "r2" {
		t.Errorf("restore: %v %+v", err, g.State().Rollout)
	}
}

func TestFSM_更新の確認結果を記録する(t *testing.T) {
	f := raftstore.NewFSM()
	c := domain.UpdateCheck{At: time.Unix(5, 0).UTC(), By: "n1", Packages: map[string][]domain.PackageVersion{"db-branch": {{Version: "1.1.0"}}}}
	apply(t, f, raftstore.PutUpdateCheck(c))
	if got := f.State().Update; got == nil || got.By != "n1" || got.Packages["db-branch"][0].Version != "1.1.0" {
		t.Errorf("check = %+v", got)
	}
	f.State().Update.Packages["db-branch"][0].Version = "x"
	if f.State().Update.Packages["db-branch"][0].Version != "1.1.0" {
		t.Error("State shares the check")
	}
	for _, c := range []raftstore.Command{{Op: "put_update_check"}, {Op: "start_rollout"}, {Op: "record_rollout"}} {
		if res := f.Apply(&raft.Log{Data: mustEncode(c)}); res == nil {
			t.Errorf("%s without its data must fail", c.Op)
		}
	}
}

func TestFSM_レプリカ先の設定はput_baseで消えず空リストと未設定を区別しコピーを返す(t *testing.T) {
	f := raftstore.NewFSM()
	apply(t, f, raftstore.PutBase(domain.Base{Name: name("p"), Node: "n1", Snapshots: []domain.BaseSnapshot{{Name: "s1"}}}))
	if b := f.State().Bases["p"]; b.ReplicaNodes != nil {
		t.Fatalf("default must be every node: %v", b.ReplicaNodes)
	}
	apply(t, f, raftstore.SetBaseReplicaNodes(name("p"), &[]string{}))
	data, _ := raftstore.SetBaseReplicaNodes(name("p"), &[]string{}).Encode()
	if !strings.Contains(string(data), `"nodes":[]`) {
		t.Errorf("empty list must be written as []: %s", data)
	}
	apply(t, f, raftstore.PutBase(domain.Base{Name: name("p"), Node: "n1", Status: domain.BaseReady}))
	if b := f.State().Bases["p"]; b.ReplicaNodes == nil || len(*b.ReplicaNodes) != 0 || b.Status != domain.BaseReady {
		t.Errorf("put_base lost the setting: %+v", b)
	}
	apply(t, f, raftstore.SetBaseReplicaNodes(name("p"), &[]string{"n2"}))
	(*f.State().Bases["p"].ReplicaNodes)[0] = "mutated"
	if (*f.State().Bases["p"].ReplicaNodes)[0] != "n2" {
		t.Error("State shares the list")
	}
	apply(t, f, raftstore.SetBaseReplicaNodes(name("p"), nil))
	if f.State().Bases["p"].ReplicaNodes != nil {
		t.Error("null must mean every node again")
	}
	apply(t, f, raftstore.SetBaseReplicaNodes(name("p"), &[]string{"n2"}))
	apply(t, f, raftstore.InsertBase(domain.Base{Name: name("q"), ReplicaNodes: &[]string{"x"}}))
	if f.State().Bases["q"].ReplicaNodes != nil {
		t.Error("insert_base must not carry the setting")
	}
	apply(t, f, raftstore.DeleteBase(name("p")))
	if _, ok := f.State().Bases["p"]; ok {
		t.Error("delete_base drops the base with its setting")
	}
	if res := f.Apply(&raft.Log{Data: mustEncode(raftstore.SetBaseReplicaNodes(name("gone"), nil))}); res == nil {
		t.Error("setting of a missing base: want error")
	}
}

func TestFSM_remove_replicaはそのノードの記録だけを消す(t *testing.T) {
	f := raftstore.NewFSM()
	apply(t, f, raftstore.PutBase(domain.Base{Name: name("p"), Node: "n1"}))
	apply(t, f, raftstore.AddReplica(name("p"), "s1", "n2"))
	apply(t, f, raftstore.AddReplica(name("p"), "s1", "n3"))
	apply(t, f, raftstore.RemoveReplica(name("p"), "n2"))
	if r := f.State().Bases["p"].Replicas["s1"]; len(r) != 1 || r[0] != "n3" {
		t.Errorf("replicas = %v", r)
	}
	if res := f.Apply(&raft.Log{Data: mustEncode(raftstore.RemoveReplica(name("gone"), "n2"))}); res == nil {
		t.Error("missing base: want error")
	}
}

func TestFSM_匿名の上限はコマンドで保存されput_baseで消えず継承に戻せコピーを返す(t *testing.T) {
	f := raftstore.NewFSM()
	apply(t, f, raftstore.PutBase(domain.Base{Name: name("p"), Node: "n1"}))
	if b := f.State().Bases["p"]; !b.Anonymous.Inherits() {
		t.Fatalf("default must inherit: %+v", b.Anonymous)
	}
	three := 3
	cmd := raftstore.SetBaseAnonymous(name("p"), domain.AnonymousLimits{MaxBranches: &three, MaxTTL: 4 * time.Hour})
	// The command survives a trip through the log (encode, decode, apply).
	data, err := cmd.Encode()
	if err != nil {
		t.Fatal(err)
	}
	back, err := raftstore.DecodeCommand(data)
	if err != nil {
		t.Fatal(err)
	}
	if back.Op != "set_base_anonymous" || back.Needs() != 14 {
		t.Errorf("op %q needs protocol %d", back.Op, back.Needs())
	}
	apply(t, f, back)
	b := f.State().Bases["p"]
	if b.Anonymous.MaxBranches == nil || *b.Anonymous.MaxBranches != 3 || b.Anonymous.MaxTTL != 4*time.Hour {
		t.Fatalf("not stored: %+v", b.Anonymous)
	}
	// A base update written from an older read must not drop the limits.
	apply(t, f, raftstore.PutBase(domain.Base{Name: name("p"), Node: "n1", Status: domain.BaseReady}))
	if b = f.State().Bases["p"]; b.Anonymous.MaxBranches == nil || b.Status != domain.BaseReady {
		t.Errorf("put_base lost the limits: %+v", b)
	}
	// State() hands out copies.
	*f.State().Bases["p"].Anonymous.MaxBranches = 99
	if *f.State().Bases["p"].Anonymous.MaxBranches != 3 {
		t.Error("State shares the limit")
	}
	// 0 (no anonymous branches) is different from inherit.
	zero := 0
	apply(t, f, raftstore.SetBaseAnonymous(name("p"), domain.AnonymousLimits{MaxBranches: &zero}))
	if b = f.State().Bases["p"]; b.Anonymous.MaxBranches == nil || !b.Anonymous.Disabled() {
		t.Errorf("0 must be kept: %+v", b.Anonymous)
	}
	// It is part of the snapshot.
	snap, _ := f.Snapshot()
	var buf bytes.Buffer
	if err := snap.Persist(&sink{Buffer: &buf}); err != nil {
		t.Fatal(err)
	}
	g := raftstore.NewFSM()
	if err := g.Restore(io.NopCloser(&buf)); err != nil || !g.State().Bases["p"].Anonymous.Disabled() {
		t.Errorf("restore: %v %+v", err, g.State().Bases["p"].Anonymous)
	}
	apply(t, f, raftstore.SetBaseAnonymous(name("p"), domain.AnonymousLimits{}))
	if !f.State().Bases["p"].Anonymous.Inherits() {
		t.Error("the zero value must inherit again")
	}
	apply(t, f, raftstore.SetBaseAnonymous(name("p"), domain.AnonymousLimits{MaxBranches: &three}))
	apply(t, f, raftstore.InsertBase(domain.Base{Name: name("q"), Anonymous: domain.AnonymousLimits{MaxBranches: &three}}))
	if !f.State().Bases["q"].Anonymous.Inherits() {
		t.Error("insert_base must not carry the limits")
	}
	if res := f.Apply(&raft.Log{Data: mustEncode(raftstore.SetBaseAnonymous(name("gone"), domain.AnonymousLimits{}))}); res == nil {
		t.Error("limits of a missing base: want error")
	}
}

func TestFSM_BaseConfigOverrideの保存とPutBaseでの維持とスナップショット復元(t *testing.T) {
	f := raftstore.NewFSM()
	apply(t, f, raftstore.PutBase(domain.Base{Name: name("p"), Node: "n1"}))
	cmd := raftstore.SetBaseConfig(name("p"), "max_connections=300\n")
	data, err := cmd.Encode()
	if err != nil {
		t.Fatal(err)
	}
	back, err := raftstore.DecodeCommand(data)
	if err != nil {
		t.Fatal(err)
	}
	if back.Op != "set_base_config" || back.Needs() != domain.ProtocolDBConfigOverride {
		t.Errorf("op %q needs protocol %d, want %d", back.Op, back.Needs(), domain.ProtocolDBConfigOverride)
	}
	apply(t, f, back)
	if b := f.State().Bases["p"]; b.ConfigOverride != "max_connections=300\n" {
		t.Fatalf("ConfigOverride = %q", b.ConfigOverride)
	}
	// PutBase from an older read must preserve ConfigOverride.
	apply(t, f, raftstore.PutBase(domain.Base{Name: name("p"), Node: "n1", Status: domain.BaseReady}))
	if b := f.State().Bases["p"]; b.ConfigOverride != "max_connections=300\n" || b.Status != domain.BaseReady {
		t.Errorf("put_base lost config_override: %+v", b)
	}
	// Snapshot/restore preserves ConfigOverride.
	snap, _ := f.Snapshot()
	var buf bytes.Buffer
	if err := snap.Persist(&sink{Buffer: &buf}); err != nil {
		t.Fatal(err)
	}
	g := raftstore.NewFSM()
	if err := g.Restore(io.NopCloser(&buf)); err != nil || g.State().Bases["p"].ConfigOverride != "max_connections=300\n" {
		t.Errorf("restore: %v %q", err, g.State().Bases["p"].ConfigOverride)
	}
	// Clearing sets it back to empty.
	apply(t, f, raftstore.SetBaseConfig(name("p"), ""))
	if f.State().Bases["p"].ConfigOverride != "" {
		t.Errorf("expected cleared config_override, got %q", f.State().Bases["p"].ConfigOverride)
	}
	// InsertBase does not carry ConfigOverride.
	apply(t, f, raftstore.InsertBase(domain.Base{Name: name("q"), ConfigOverride: "max_connections=999"}))
	if f.State().Bases["q"].ConfigOverride != "" {
		t.Error("insert_base must not carry config_override")
	}
	if res := f.Apply(&raft.Log{Data: mustEncode(raftstore.SetBaseConfig(name("gone"), "max_connections=100"))}); res == nil {
		t.Error("config of a missing base: want error")
	}
}

func TestFSM_AutoPause_ベースの自動停止設定とブランチの自動停止状態を保持しプロトコル41が必要(t *testing.T) {
	f := raftstore.NewFSM()
	apply(t, f, raftstore.PutBase(domain.Base{Name: name("p"), Node: "n1"}))
	twoH := 2 * time.Hour
	cmd := raftstore.SetBaseIdlePause(name("p"), &twoH)
	data, err := cmd.Encode()
	if err != nil {
		t.Fatal(err)
	}
	back, err := raftstore.DecodeCommand(data)
	if err != nil {
		t.Fatal(err)
	}
	if back.Op != "set_base_idle_pause" || back.Needs() != domain.ProtocolAutoPause {
		t.Errorf("op %q needs protocol %d, want %d", back.Op, back.Needs(), domain.ProtocolAutoPause)
	}
	apply(t, f, back)
	if b := f.State().Bases["p"]; b.IdlePause == nil || *b.IdlePause != twoH {
		t.Fatalf("IdlePause = %v, want %v", b.IdlePause, twoH)
	}
	// PutBase preserves IdlePause.
	apply(t, f, raftstore.PutBase(domain.Base{Name: name("p"), Node: "n1", Status: domain.BaseReady}))
	if b := f.State().Bases["p"]; b.IdlePause == nil || *b.IdlePause != twoH {
		t.Errorf("put_base lost IdlePause: %+v", b)
	}
	// Off (0) round-trips distinctly from nil (inherit).
	off := time.Duration(0)
	offCmd, err := raftstore.DecodeCommand(mustEncode(raftstore.SetBaseIdlePause(name("p"), &off)))
	if err != nil {
		t.Fatal(err)
	}
	apply(t, f, offCmd)
	if b := f.State().Bases["p"]; b.IdlePause == nil || *b.IdlePause != 0 {
		t.Errorf("IdlePause = %v, want &0", b.IdlePause)
	}
	apply(t, f, raftstore.SetBaseIdlePause(name("p"), nil))
	if b := f.State().Bases["p"]; b.IdlePause != nil {
		t.Errorf("IdlePause = %v, want nil", b.IdlePause)
	}
	if res := f.Apply(&raft.Log{Data: mustEncode(raftstore.SetBaseIdlePause(name("gone"), &twoH))}); res == nil {
		t.Error("set_base_idle_pause of missing base: want error")
	}

	// Branch carrying auto-pause fields requires ProtocolAutoPause.
	ts := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	brCmd := raftstore.PutBranch(domain.Branch{
		Name: name("b1"), Base: name("p"), Status: domain.BranchPaused,
		IdlePause: &twoH, PausedReason: domain.PausedReasonIdle, LastConnectedAt: &ts,
	})
	if brCmd.Needs() != domain.ProtocolAutoPause {
		t.Errorf("branch with auto-pause fields Needs() = %d, want %d", brCmd.Needs(), domain.ProtocolAutoPause)
	}
	plainBrCmd := raftstore.PutBranch(domain.Branch{Name: name("b2"), Base: name("p"), Status: domain.BranchReady})
	if plainBrCmd.Needs() >= domain.ProtocolAutoPause {
		t.Errorf("plain branch Needs() = %d, want < %d", plainBrCmd.Needs(), domain.ProtocolAutoPause)
	}
}

func TestFSM_ノードのシステム情報とスナップショットの作成元ディストリビューションを保持する(t *testing.T) {
	// Both travel inside put_node and put_base: no new command, no Protocol bump.
	f := raftstore.NewFSM()
	n := domain.Node{Name: "node4", System: domain.NodeSystem{Distro: "ubuntu-26.04", OS: "Ubuntu 26.04.1 LTS", Kernel: "7.0.0-14-generic", ZFS: "2.4.0"}}
	b := domain.Base{Name: name("prod"), Snapshots: []domain.BaseSnapshot{{Name: "s1", Distro: "ubuntu-24.04"}}}
	apply(t, f, raftstore.PutNode(n))
	apply(t, f, raftstore.PutBase(b))
	st := f.State()
	if st.Nodes["node4"].System != n.System || st.Bases["prod"].Snapshots[0].Distro != "ubuntu-24.04" {
		t.Errorf("state = %+v", st)
	}
}

func TestFSM_ユーザーidは最初の記録だけが残り不完全なコマンドは拒否される(t *testing.T) {
	f := raftstore.NewFSM()
	apply(t, f, raftstore.InitServiceIDs(domain.ServiceIDs{UID: 109, GID: 112}))
	apply(t, f, raftstore.InitServiceIDs(domain.ServiceIDs{UID: 103, GID: 109}))
	if got := f.State().ServiceIDs; got == nil || *got != (domain.ServiceIDs{UID: 109, GID: 112}) {
		t.Errorf("recorded %v", got)
	}
	if raftstore.InitServiceIDs(domain.ServiceIDs{UID: 1, GID: 1}).Needs() != 15 {
		t.Error("init_service_ids needs protocol 15")
	}
	g := raftstore.NewFSM()
	for _, c := range []raftstore.Command{{Op: "init_service_ids"}, raftstore.InitServiceIDs(domain.ServiceIDs{UID: 5})} {
		if r := g.Apply(&raft.Log{Data: mustEncode(c)}); r == nil {
			t.Errorf("%+v: want error", c)
		}
	}
}

func TestFSM_クラスタidは最初の記録だけが残りスナップショットで復元され不正なコマンドは拒否される(t *testing.T) {
	first, second := strings.Repeat("a1", 16), strings.Repeat("b2", 16)
	f := raftstore.NewFSM()
	if f.State().ClusterID != "" {
		t.Fatal("最初は空")
	}
	apply(t, f, raftstore.InitClusterID(first))
	apply(t, f, raftstore.InitClusterID(second))
	if got := f.State().ClusterID; got != first {
		t.Errorf("recorded %q", got)
	}
	if raftstore.InitClusterID(first).Needs() != 17 {
		t.Error("init_cluster_id needs protocol 17")
	}
	snap, _ := f.Snapshot()
	var buf bytes.Buffer
	if err := snap.Persist(&sink{Buffer: &buf}); err != nil {
		t.Fatal(err)
	}
	g := raftstore.NewFSM()
	if err := g.Restore(io.NopCloser(&buf)); err != nil || g.State().ClusterID != first {
		t.Errorf("restored %q %v", g.State().ClusterID, err)
	}
	h := raftstore.NewFSM()
	for _, id := range []string{"", "short", strings.ToUpper(first), first + "0"} {
		if r := h.Apply(&raft.Log{Data: mustEncode(raftstore.InitClusterID(id))}); r == nil {
			t.Errorf("%q: want error", id)
		}
	}
	if h.State().ClusterID != "" {
		t.Error("不正な id は残らない")
	}
}

func TestFSM_ブランチのランタイムと操作の結果をそのまま保持する(t *testing.T) {
	// Both travel inside put_branch and put_operation; protocol 16 gates the feature.
	if raftstore.Protocol < domain.ProtocolBranchRuntime {
		t.Fatalf("Protocol %d is below the one branch upgrades need (%d)", raftstore.Protocol, domain.ProtocolBranchRuntime)
	}
	f := raftstore.NewFSM()
	b := domain.Branch{Name: name("x"), Base: name("prod"), Runtime: domain.RuntimeRef{Engine: domain.MySQL, Version: "8.4.13"}, Status: domain.BranchUpgrading, LegacyAuth: true}
	apply(t, f, raftstore.PutBranch(b))
	apply(t, f, raftstore.PutOperation(operation.Operation{ID: "op_1", Kind: "branch.upgrade", State: operation.Failed, Result: json.RawMessage(`{"status":"rolled_back"}`)}))
	st := f.State()
	if st.Branches["x"] != b || string(st.Operations["op_1"].Result) != `{"status":"rolled_back"}` {
		t.Errorf("state = %+v", st)
	}
}

func TestFSM_ランタイムモジュールの種類と配布元はスナップショットで往復し_従来のモジュールの保存形式は変わらない(t *testing.T) {
	f := raftstore.NewFSM()
	apply(t, f, raftstore.PutModule(domain.ModuleSpec{Name: "auth", Version: "1.0", Wanted: true}))
	apply(t, f, raftstore.PutModule(domain.ModuleSpec{Name: "rt-clickhouse", Version: "0.3.0", Wanted: true, Kind: domain.ModuleKindRuntime, Source: domain.SourceLocal}))

	snap, err := f.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := snap.Persist(&sink{Buffer: &buf}); err != nil {
		t.Fatal(err)
	}
	snap.Release()
	stored := buf.String()
	if !strings.Contains(stored, `{"name":"auth","version":"1.0","wanted":true}`) {
		t.Errorf("a plain module is stored differently from before:\n%s", stored)
	}

	g := raftstore.NewFSM()
	if err := g.Restore(io.NopCloser(&buf)); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(f.State(), g.State()) {
		t.Errorf("restored %+v, want %+v", g.State(), f.State())
	}
	if m := g.State().Modules["rt-clickhouse"]; m.Kind != domain.ModuleKindRuntime || m.Source != domain.SourceLocal {
		t.Errorf("runtime module after restore = %+v", m)
	}
}

func TestFSM_delete_moduleで記録を消し冪等でスナップショット往復後も復元されない(t *testing.T) {
	if got := raftstore.DeleteModule("audit").Needs(); got != 22 {
		t.Fatalf("DeleteModule.Needs() = %d, want 22", got)
	}
	f := raftstore.NewFSM()
	// Deleting on empty state is idempotent.
	apply(t, f, raftstore.DeleteModule("missing"))
	apply(t, f, raftstore.PutModule(domain.ModuleSpec{Name: "audit", Version: "1.0", Wanted: false}))
	apply(t, f, raftstore.PutModule(domain.ModuleSpec{Name: "proxysql", Version: "1.0", Wanted: true}))

	apply(t, f, raftstore.DeleteModule("audit"))
	if _, ok := f.State().Modules["audit"]; ok {
		t.Fatalf("audit still present: %+v", f.State().Modules)
	}
	if _, ok := f.State().Modules["proxysql"]; !ok {
		t.Fatalf("proxysql disappeared: %+v", f.State().Modules)
	}
	// Applying twice is idempotent.
	apply(t, f, raftstore.DeleteModule("audit"))

	snap, err := f.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := snap.Persist(&sink{Buffer: &buf}); err != nil {
		t.Fatal(err)
	}
	snap.Release()

	g := raftstore.NewFSM()
	if err := g.Restore(io.NopCloser(&buf)); err != nil {
		t.Fatal(err)
	}
	if _, ok := g.State().Modules["audit"]; ok {
		t.Errorf("deleted module came back after snapshot restore: %+v", g.State().Modules)
	}
	if _, ok := g.State().Modules["proxysql"]; !ok {
		t.Errorf("kept module missing after snapshot restore: %+v", g.State().Modules)
	}
}

func TestFSM_migrate_branch_ownerで所有者を原子的に移行しput_branchが旧ノードからの欠落で消さない(t *testing.T) {
	if got := raftstore.MigrateBranchOwner(name("x"), "token:abc", "ci").Needs(); got != domain.ProtocolBranchOwnerID {
		t.Fatalf("MigrateBranchOwner.Needs() = %d, want %d", got, domain.ProtocolBranchOwnerID)
	}
	f := raftstore.NewFSM()
	exp := time.Date(2026, 11, 12, 0, 0, 0, 0, time.UTC)
	apply(t, f, raftstore.PutBranch(domain.Branch{Name: name("x"), Base: name("prod"), Status: domain.BranchReady, Owner: "ci", ExpiresAt: &exp}))
	apply(t, f, raftstore.PutBranch(domain.Branch{Name: name("noowner"), Base: name("prod"), Status: domain.BranchReady}))

	apply(t, f, raftstore.MigrateBranchOwner(name("x"), "token:abc", "ci"))
	got := f.State().Branches["x"]
	if got.Owner != "token:abc" || got.OwnerName != "ci" || got.ExpiresAt == nil || !got.ExpiresAt.Equal(exp) {
		t.Fatalf("migrated = %+v", got)
	}
	// Idempotent: second migration does not overwrite.
	apply(t, f, raftstore.MigrateBranchOwner(name("x"), "token:evil", "evil"))
	if got = f.State().Branches["x"]; got.Owner != "token:abc" || got.OwnerName != "ci" {
		t.Errorf("overwritten = %+v", got)
	}
	// Empty owner and missing branch are no-ops.
	apply(t, f, raftstore.MigrateBranchOwner(name("noowner"), "token:z", "z"))
	if got = f.State().Branches["noowner"]; got.Owner != "" || got.OwnerName != "" {
		t.Errorf("empty owner modified = %+v", got)
	}
	apply(t, f, raftstore.MigrateBranchOwner(name("missing"), "token:z", "z"))

	// An older node's put_branch (without owner_name) keeps OwnerName for the same owner.
	apply(t, f, raftstore.PutBranch(domain.Branch{Name: name("x"), Base: name("prod"), Status: domain.BranchPaused, Owner: "token:abc"}))
	if got = f.State().Branches["x"]; got.Status != domain.BranchPaused || got.OwnerName != "ci" {
		t.Errorf("put_branch dropped OwnerName = %+v", got)
	}

	// Incomplete command is rejected cleanly.
	if res := f.Apply(&raft.Log{Data: mustEncode(raftstore.Command{Op: "migrate_branch_owner"})}); res == nil {
		t.Error("incomplete migrate_branch_owner: want error")
	}

	// Survives snapshot/restore.
	snap, err := f.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := snap.Persist(&sink{Buffer: &buf}); err != nil {
		t.Fatal(err)
	}
	snap.Release()
	g := raftstore.NewFSM()
	if err := g.Restore(io.NopCloser(&buf)); err != nil {
		t.Fatal(err)
	}
	if got = g.State().Branches["x"]; got.Owner != "token:abc" || got.OwnerName != "ci" {
		t.Errorf("after restore = %+v", got)
	}
}

func TestProtocol_未使用の版を予約せず新機能は現行より大きい版を割り当てる(t *testing.T) {
	src, err := os.ReadFile("fsm.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(src), "reserved for") {
		t.Fatal("fsm.go reserves protocol numbers; new features take the next number above Protocol instead")
	}
	// Every protocol a domain constant names is one this binary speaks.
	for _, p := range []int{domain.ProtocolBranchRuntime, domain.ProtocolBranchPause, domain.ProtocolRuntimeModules, domain.ProtocolModuleForget, domain.ProtocolBranchOwnerID, domain.ProtocolSessionRevocation, domain.ProtocolBranchFork, domain.ProtocolBranchMerge, domain.ProtocolJoinToken, domain.ProtocolPersonalTokenRoles, domain.ProtocolDBConfigOverride, domain.ProtocolTunnelRevocation} {
		if p > raftstore.Protocol {
			t.Fatalf("protocol %d is above Protocol %d", p, raftstore.Protocol)
		}
	}
}

func TestFSM_revoke_sessionはログアウト済みセッションを記録し期限切れの記録を片付けスナップショットに残る(t *testing.T) {
	if got := raftstore.RevokeSession("s1", time.Unix(2000, 0), time.Unix(1000, 0)).Needs(); got != domain.ProtocolSessionRevocation {
		t.Fatalf("Needs() = %d, want %d", got, domain.ProtocolSessionRevocation)
	}
	f := raftstore.NewFSM()
	apply(t, f, raftstore.RevokeSession("old", time.Unix(1500, 0), time.Unix(1000, 0)))
	apply(t, f, raftstore.RevokeSession("s1", time.Unix(5000, 0), time.Unix(1700, 0))) // within the grace: "old" stays
	if !f.SessionRevoked("old") {
		t.Error("record dropped inside the clock-skew grace")
	}
	apply(t, f, raftstore.RevokeSession("s1", time.Unix(5000, 0), time.Unix(2000, 0))) // prunes "old"
	if f.SessionRevoked("old") {
		t.Error("expired record kept")
	}
	if !f.SessionRevoked("s1") || f.SessionRevoked("other") {
		t.Error("s1 must be revoked and only s1")
	}
	// Already-expired sessions need no record.
	apply(t, f, raftstore.RevokeSession("late", time.Unix(1000, 0), time.Unix(2000, 0)))
	if f.SessionRevoked("late") {
		t.Error("record for an expired session")
	}
	// Survives a snapshot; State() hands out copies.
	snap, _ := f.Snapshot()
	var buf bytes.Buffer
	_ = snap.Persist(&sink{Buffer: &buf})
	g := raftstore.NewFSM()
	if err := g.Restore(io.NopCloser(&buf)); err != nil || !g.SessionRevoked("s1") {
		t.Errorf("after restore: %v", err)
	}
	f.State().RevokedSessions["s1"] = 0
	if !f.SessionRevoked("s1") {
		t.Error("State shares the revocation map")
	}
	// Without its data the command fails cleanly.
	if _, ok := f.Apply(&raft.Log{Data: []byte(`{"op":"revoke_session"}`)}).(error); !ok {
		t.Error("revoke_session without data must fail")
	}
}

func TestFSM_フォークしたブランチの項目がスナップショットでも失われずプロトコル25を要求する(t *testing.T) {
	parent, _ := domain.ParseName("parent")
	child, _ := domain.ParseName("child")
	rt := domain.RuntimeRef{Engine: domain.MySQL, Version: "8.4.13"}
	forked := domain.Branch{
		Name: child, Base: name("prod"), Snapshot: "s1", Runtime: rt, Status: domain.BranchReady,
		ParentBranch: parent, ParentSnapshot: "fork-child", ForkRuntime: rt, ForkLegacyAuth: true,
	}
	if got := raftstore.InsertBranch(forked).Needs(); got != domain.ProtocolBranchFork {
		t.Fatalf("InsertBranch(forked).Needs() = %d, want %d", got, domain.ProtocolBranchFork)
	}
	if got := raftstore.PutBranch(forked).Needs(); got != domain.ProtocolBranchFork {
		t.Fatalf("PutBranch(forked).Needs() = %d, want %d", got, domain.ProtocolBranchFork)
	}
	forkingParent := domain.Branch{Name: parent, Status: domain.BranchForking}
	if got := raftstore.PutBranch(forkingParent).Needs(); got != domain.ProtocolBranchFork {
		t.Fatalf("PutBranch(forking).Needs() = %d, want %d", got, domain.ProtocolBranchFork)
	}
	plain := domain.Branch{Name: parent, Status: domain.BranchReady}
	if got := raftstore.PutBranch(plain).Needs(); got != 1 {
		t.Fatalf("PutBranch(plain).Needs() = %d, want 1", got)
	}
	f := raftstore.NewFSM()
	apply(t, f, raftstore.InsertBranch(forked))
	snap, err := f.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := snap.Persist(&sink{Buffer: &buf}); err != nil {
		t.Fatal(err)
	}
	snap.Release()
	g := raftstore.NewFSM()
	if err := g.Restore(io.NopCloser(&buf)); err != nil {
		t.Fatal(err)
	}
	got := g.State().Branches["child"]
	if got.ParentBranch != parent || got.ParentSnapshot != "fork-child" || got.ForkRuntime != rt || !got.ForkLegacyAuth {
		t.Fatalf("after restore = %+v", got)
	}
}

func TestFSM_マージ中のブランチはプロトコル26を要求しスナップショットでも維持される(t *testing.T) {
	if raftstore.Protocol < domain.ProtocolBranchMerge {
		t.Fatalf("raftstore.Protocol = %d, below %d", raftstore.Protocol, domain.ProtocolBranchMerge)
	}
	br := domain.Branch{Name: name("feature-x"), Base: name("prod"), Status: domain.BranchMerging}
	if got := raftstore.PutBranch(br).Needs(); got != domain.ProtocolBranchMerge {
		t.Fatalf("PutBranch(merging).Needs() = %d, want %d", got, domain.ProtocolBranchMerge)
	}
	if got := raftstore.InsertBranch(br).Needs(); got != domain.ProtocolBranchMerge {
		t.Fatalf("InsertBranch(merging).Needs() = %d, want %d", got, domain.ProtocolBranchMerge)
	}
	f := raftstore.NewFSM()
	apply(t, f, raftstore.PutBranch(br))
	if f.State().Branches["feature-x"].Status != domain.BranchMerging {
		t.Fatalf("status = %s, want %s", f.State().Branches["feature-x"].Status, domain.BranchMerging)
	}
}

func TestFSM_Joinトークンの期限と1回限り消費がプロトコル27で動きスナップショットに残る(t *testing.T) {
	if domain.ProtocolJoinToken != 27 {
		t.Fatalf("ProtocolJoinToken = %d, want 27", domain.ProtocolJoinToken)
	}
	if got := raftstore.SetJoinToken("h1", time.Unix(2000, 0)).Needs(); got != domain.ProtocolJoinToken {
		t.Fatalf("SetJoinToken.Needs() = %d, want %d", got, domain.ProtocolJoinToken)
	}
	if got := raftstore.ConsumeJoinSecret("h1", time.Unix(1000, 0)).Needs(); got != domain.ProtocolJoinToken {
		t.Fatalf("ConsumeJoinSecret.Needs() = %d, want %d", got, domain.ProtocolJoinToken)
	}

	f := raftstore.NewFSM()
	apply(t, f, raftstore.SetJoinToken("hash-1", time.Unix(2000, 0)))
	if st := f.State(); st.JoinSecretHash != "hash-1" || st.JoinSecretExpiresAt != 2000 {
		t.Fatalf("state after SetJoinToken = (%q, %d)", st.JoinSecretHash, st.JoinSecretExpiresAt)
	}

	// Snapshot preserves JoinSecretExpiresAt.
	snap, err := f.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := snap.Persist(&sink{Buffer: &buf}); err != nil {
		t.Fatal(err)
	}
	snap.Release()
	g := raftstore.NewFSM()
	if err := g.Restore(io.NopCloser(&buf)); err != nil {
		t.Fatal(err)
	}
	if st := g.State(); st.JoinSecretHash != "hash-1" || st.JoinSecretExpiresAt != 2000 {
		t.Fatalf("restored = (%q, %d)", st.JoinSecretHash, st.JoinSecretExpiresAt)
	}

	// Wrong secret fails and leaves the valid token intact.
	if err, _ := g.Apply(&raft.Log{Data: mustEncode(raftstore.ConsumeJoinSecret("wrong", time.Unix(1000, 0)))}).(error); !errors.Is(err, raftstore.ErrInvalidJoinSecret) {
		t.Fatalf("wrong secret = %v, want ErrInvalidJoinSecret", err)
	}
	// Valid secret succeeds once and clears the state.
	apply(t, g, raftstore.ConsumeJoinSecret("hash-1", time.Unix(1000, 0)))
	if st := g.State(); st.JoinSecretHash != "" || st.JoinSecretExpiresAt != 0 {
		t.Fatalf("state after consume = (%q, %d)", st.JoinSecretHash, st.JoinSecretExpiresAt)
	}
	// Reusing the consumed secret fails.
	if err, _ := g.Apply(&raft.Log{Data: mustEncode(raftstore.ConsumeJoinSecret("hash-1", time.Unix(1000, 0)))}).(error); !errors.Is(err, raftstore.ErrInvalidJoinSecret) {
		t.Fatalf("reuse = %v, want ErrInvalidJoinSecret", err)
	}

	// Expired token is rejected and cleared.
	apply(t, f, raftstore.SetJoinToken("hash-exp", time.Unix(2000, 0)))
	if err, _ := f.Apply(&raft.Log{Data: mustEncode(raftstore.ConsumeJoinSecret("hash-exp", time.Unix(2000, 0)))}).(error); !errors.Is(err, raftstore.ErrExpiredJoinSecret) {
		t.Fatalf("expired = %v, want ErrExpiredJoinSecret", err)
	}
	if st := f.State(); st.JoinSecretHash != "" || st.JoinSecretExpiresAt != 0 {
		t.Fatalf("expired token not cleared: (%q, %d)", st.JoinSecretHash, st.JoinSecretExpiresAt)
	}

	// Legacy set_join_secret clears expiry and can be consumed once after upgrade.
	apply(t, f, raftstore.SetJoinToken("hash-2", time.Unix(2000, 0)))
	apply(t, f, raftstore.SetJoinSecret("legacy-hash"))
	if st := f.State(); st.JoinSecretHash != "legacy-hash" || st.JoinSecretExpiresAt != 0 {
		t.Fatalf("after legacy set_join_secret = (%q, %d)", st.JoinSecretHash, st.JoinSecretExpiresAt)
	}
	apply(t, f, raftstore.ConsumeJoinSecret("legacy-hash", time.Unix(9999, 0)))

	// Incomplete commands fail cleanly.
	for _, raw := range []string{`{"op":"set_join_token","name":"h"}`, `{"op":"set_join_token","expires":10}`, `{"op":"consume_join_secret","name":"h"}`, `{"op":"consume_join_secret","at":10}`} {
		if _, ok := f.Apply(&raft.Log{Data: []byte(raw)}).(error); !ok {
			t.Errorf("%s: want error", raw)
		}
	}
}

func TestFSM_個人トークンのOwnerRolesはプロトコル28を要求しスナップショットに残る(t *testing.T) {
	if domain.ProtocolPersonalTokenRoles != 28 {
		t.Fatalf("ProtocolPersonalTokenRoles = %d, want 28", domain.ProtocolPersonalTokenRoles)
	}
	svcTok := domain.APIToken{ID: "svc1", Name: "ci", Scope: domain.ScopeBranches}
	if got := raftstore.PutToken(svcTok).Needs(); got != 8 {
		t.Fatalf("PutToken(service).Needs() = %d, want 8", got)
	}
	personalTok := domain.APIToken{ID: "per1", Name: "mcp", Scope: domain.ScopeBranches, Owner: "sso:alice", OwnerName: "Alice", OwnerRoles: []string{"viewer"}}
	if got := raftstore.PutToken(personalTok).Needs(); got != domain.ProtocolPersonalTokenRoles {
		t.Fatalf("PutToken(personal with roles).Needs() = %d, want %d", got, domain.ProtocolPersonalTokenRoles)
	}

	f := raftstore.NewFSM()
	apply(t, f, raftstore.PutToken(personalTok))
	// Mutating returned slice must not mutate FSM state.
	st := f.State()
	st.Tokens["per1"].OwnerRoles[0] = "tampered"

	snap, err := f.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := snap.Persist(&sink{Buffer: &buf}); err != nil {
		t.Fatal(err)
	}
	snap.Release()
	g := raftstore.NewFSM()
	if err := g.Restore(io.NopCloser(&buf)); err != nil {
		t.Fatal(err)
	}
	got := g.State().Tokens["per1"]
	if len(got.OwnerRoles) != 1 || got.OwnerRoles[0] != "viewer" {
		t.Fatalf("after restore OwnerRoles = %v, want [viewer]", got.OwnerRoles)
	}
}

func TestFSM_サービストークンの制限はプロトコル29を要求しスナップショットに残る(t *testing.T) {
	if domain.ProtocolServiceTokenRestrictions != 29 {
		t.Fatalf("ProtocolServiceTokenRestrictions = %d, want 29", domain.ProtocolServiceTokenRestrictions)
	}
	baseTok := domain.APIToken{ID: "svc_b", Name: "ci-base", Scope: domain.ScopeBranches, Bases: []string{"shop"}}
	if got := raftstore.PutToken(baseTok).Needs(); got != domain.ProtocolServiceTokenRestrictions {
		t.Fatalf("PutToken(service with bases).Needs() = %d, want %d", got, domain.ProtocolServiceTokenRestrictions)
	}
	teamTok := domain.APIToken{ID: "svc_t", Name: "ci-team", Scope: domain.ScopeBranches, Team: "payments"}
	if got := raftstore.PutToken(teamTok).Needs(); got != domain.ProtocolServiceTokenRestrictions {
		t.Fatalf("PutToken(service with team).Needs() = %d, want %d", got, domain.ProtocolServiceTokenRestrictions)
	}

	f := raftstore.NewFSM()
	apply(t, f, raftstore.PutToken(domain.APIToken{
		ID: "svc1", Name: "ci", Scope: domain.ScopeBranches, Bases: []string{"shop"}, Team: "payments",
	}))
	st := f.State()
	st.Tokens["svc1"].Bases[0] = "tampered"

	snap, err := f.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := snap.Persist(&sink{Buffer: &buf}); err != nil {
		t.Fatal(err)
	}
	snap.Release()
	g := raftstore.NewFSM()
	if err := g.Restore(io.NopCloser(&buf)); err != nil {
		t.Fatal(err)
	}
	got := g.State().Tokens["svc1"]
	if len(got.Bases) != 1 || got.Bases[0] != "shop" || got.Team != "payments" {
		t.Fatalf("after restore = %+v, want Bases:[shop] Team:payments", got)
	}
}

func TestFSM_統計更新中のブランチはプロトコル31を要求しスナップショットに残る(t *testing.T) {
	if raftstore.Protocol < domain.ProtocolPGMajorUpgrade {
		t.Fatalf("raftstore.Protocol = %d, below %d", raftstore.Protocol, domain.ProtocolPGMajorUpgrade)
	}
	br := domain.Branch{Name: name("pg19"), Base: name("pg18"), Status: domain.BranchReady, StatsUpdating: true, StatsWarning: "analyze slow"}
	if got := raftstore.PutBranch(br).Needs(); got != domain.ProtocolPGMajorUpgrade {
		t.Fatalf("PutBranch(stats).Needs() = %d, want %d", got, domain.ProtocolPGMajorUpgrade)
	}
	if got := raftstore.InsertBranch(br).Needs(); got != domain.ProtocolPGMajorUpgrade {
		t.Fatalf("InsertBranch(stats).Needs() = %d, want %d", got, domain.ProtocolPGMajorUpgrade)
	}
	plain := domain.Branch{Name: name("plain"), Base: name("pg18"), Status: domain.BranchReady}
	if got := raftstore.PutBranch(plain).Needs(); got != 1 {
		t.Fatalf("PutBranch(plain).Needs() = %d, want 1", got)
	}

	f := raftstore.NewFSM()
	apply(t, f, raftstore.PutBranch(br))
	snap, err := f.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := snap.Persist(&sink{Buffer: &buf}); err != nil {
		t.Fatal(err)
	}
	snap.Release()
	g := raftstore.NewFSM()
	if err := g.Restore(io.NopCloser(&buf)); err != nil {
		t.Fatal(err)
	}
	got := g.State().Branches["pg19"]
	if !got.StatsUpdating || got.StatsWarning != "analyze slow" {
		t.Fatalf("restored = %+v", got)
	}
}

func TestFSM_PHCパスワードハッシュはプロトコル32を要求する(t *testing.T) {
	if raftstore.Protocol < domain.ProtocolPHCPassword {
		t.Fatalf("raftstore.Protocol = %d, below %d", raftstore.Protocol, domain.ProtocolPHCPassword)
	}
	phcCreds := auth.Credentials{Hash: []byte("$argon2id$v=19$m=19456,t=2,p=1$c2FsdA$aGFzaA"), Generation: 1}
	if got := raftstore.SetAdmin(phcCreds).Needs(); got != domain.ProtocolPHCPassword {
		t.Fatalf("SetAdmin(PHC).Needs() = %d, want %d", got, domain.ProtocolPHCPassword)
	}
	if got := raftstore.InitAdmin(phcCreds).Needs(); got != domain.ProtocolPHCPassword {
		t.Fatalf("InitAdmin(PHC).Needs() = %d, want %d", got, domain.ProtocolPHCPassword)
	}
	phcUser := domain.User{ID: "user:a@example.com", Hash: []byte("$argon2id$v=19$m=19456,t=2,p=1$c2FsdA$aGFzaA")}
	if got := raftstore.InsertUser(phcUser).Needs(); got != domain.ProtocolPHCPassword {
		t.Fatalf("InsertUser(PHC).Needs() = %d, want %d", got, domain.ProtocolPHCPassword)
	}
	if got := raftstore.PutUser(phcUser).Needs(); got != domain.ProtocolPHCPassword {
		t.Fatalf("PutUser(PHC).Needs() = %d, want %d", got, domain.ProtocolPHCPassword)
	}
	legacyUser := domain.User{ID: "user:b@example.com", Salt: []byte("salt"), Hash: []byte("raw32")}
	if got := raftstore.PutUser(legacyUser).Needs(); got != domain.ProtocolUsers {
		t.Fatalf("PutUser(legacy).Needs() = %d, want %d", got, domain.ProtocolUsers)
	}
}

func TestFSM_SnapshotRestoreがUsersStampとModuleDataStampを更新する(t *testing.T) {
	f := raftstore.NewFSM()
	apply(t, f, raftstore.PutModuleData("auth", "k1", []byte("v1")))
	apply(t, f, raftstore.InsertUser(domain.User{ID: "user:a@x.io", Email: "a@x.io", Name: "A", SessionGen: 1}))

	snap, err := f.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := snap.Persist(&sink{Buffer: &buf}); err != nil {
		t.Fatal(err)
	}
	snap.Release()

	g := raftstore.NewFSM()
	uBefore := g.UsersStamp()
	mBefore := g.ModuleDataStamp("auth")
	if err := g.Restore(io.NopCloser(&buf)); err != nil {
		t.Fatal(err)
	}
	if uAfter := g.UsersStamp(); uAfter == uBefore || uAfter == 0 {
		t.Fatalf("UsersStamp across Restore: before=%d after=%d", uBefore, uAfter)
	}
	if mAfter := g.ModuleDataStamp("auth"); mAfter == mBefore || mAfter == "" {
		t.Fatalf("ModuleDataStamp across Restore: before=%q after=%q", mBefore, mAfter)
	}
}

func TestFSM_ランタイムのアーティファクトはプロトコル33を要求しコピーや削除とSnapshotRestoreができる(t *testing.T) {
	if raftstore.Protocol < domain.ProtocolRuntimeArtifacts {
		t.Fatalf("raftstore.Protocol = %d, below %d", raftstore.Protocol, domain.ProtocolRuntimeArtifacts)
	}
	ref := domain.RuntimeRef{Engine: domain.Postgres, Version: "18.5"}
	arts := []domain.Artifact{{URL: "https://apt.postgresql.org/a.deb", SHA256: "deadbeef", Size: 123, Ref: ref, Arch: "amd64", Part: 0}}
	putCmd := raftstore.PutRuntimeArtifacts(ref, "amd64/ubuntu-24.04", arts)
	if got := putCmd.Needs(); got != domain.ProtocolRuntimeArtifacts {
		t.Fatalf("PutRuntimeArtifacts.Needs() = %d, want %d", got, domain.ProtocolRuntimeArtifacts)
	}
	delCmd := raftstore.DeleteRuntimeArtifacts(ref)
	if got := delCmd.Needs(); got != domain.ProtocolRuntimeArtifacts {
		t.Fatalf("DeleteRuntimeArtifacts.Needs() = %d, want %d", got, domain.ProtocolRuntimeArtifacts)
	}

	f := raftstore.NewFSM()
	for _, bad := range []raftstore.Command{
		{Op: "put_runtime_artifacts"},
		{Op: "put_runtime_artifacts", Name: "postgres@18.5", Key: "amd64/ubuntu-24.04"},
		{Op: "delete_runtime_artifacts"},
	} {
		if res := f.Apply(&raft.Log{Data: mustEncode(bad)}); res == nil {
			t.Errorf("%+v without required fields must fail", bad)
		}
	}

	apply(t, f, putCmd)
	arts[0].URL = "mutated"
	st := f.State()
	got := st.RuntimeArtifacts["postgres@18.5"]["amd64/ubuntu-24.04"]
	if len(got) != 1 || got[0].URL != "https://apt.postgresql.org/a.deb" {
		t.Fatalf("stored aliased command slice: %+v", got)
	}
	got[0].URL = "mutated-state"
	if f.State().RuntimeArtifacts["postgres@18.5"]["amd64/ubuntu-24.04"][0].URL != "https://apt.postgresql.org/a.deb" {
		t.Fatal("State() shares RuntimeArtifacts slice with FSM")
	}

	var buf bytes.Buffer
	snap, err := f.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if err := snap.Persist(&sink{Buffer: &buf}); err != nil {
		t.Fatal(err)
	}
	snap.Release()

	g := raftstore.NewFSM()
	if err := g.Restore(io.NopCloser(&buf)); err != nil {
		t.Fatal(err)
	}
	if len(g.State().RuntimeArtifacts["postgres@18.5"]["amd64/ubuntu-24.04"]) != 1 {
		t.Fatalf("RuntimeArtifacts lost across Snapshot/Restore: %+v", g.State().RuntimeArtifacts)
	}

	apply(t, f, raftstore.RemoveRuntime(ref))
	if _, ok := f.State().RuntimeArtifacts["postgres@18.5"]; ok {
		t.Fatalf("RemoveRuntime did not delete RuntimeArtifacts: %+v", f.State().RuntimeArtifacts)
	}
	apply(t, f, putCmd)
	apply(t, f, delCmd)
	if _, ok := f.State().RuntimeArtifacts["postgres@18.5"]; ok {
		t.Fatalf("DeleteRuntimeArtifacts did not delete: %+v", f.State().RuntimeArtifacts)
	}
}

func TestFSM_GitHub同期のランタイムモジュールはプロトコル35を要求しAssetsを共有しない(t *testing.T) {
	if raftstore.Protocol < domain.ProtocolRuntimeModuleCluster || domain.ProtocolRuntimeModuleCluster != 35 {
		t.Fatalf("raftstore.Protocol = %d, ProtocolRuntimeModuleCluster = %d", raftstore.Protocol, domain.ProtocolRuntimeModuleCluster)
	}
	if raftstore.Protocol < domain.ProtocolRuntimeExtensions || domain.ProtocolRuntimeExtensions != 34 {
		t.Fatalf("ProtocolRuntimeExtensions = %d, below/not 34", domain.ProtocolRuntimeExtensions)
	}
	spec := domain.ModuleSpec{
		Name: "rt-clickhouse", Version: "0.2.0", Wanted: true,
		Kind: domain.ModuleKindRuntime, Source: domain.SourceGitHub,
		Repo: "github.com/db-branch/db-branch-rt-clickhouse", Tag: "v0.2.0",
		Assets: map[string]domain.ModuleAssetSpec{
			"amd64": {Name: "a.tar.gz", URL: "https://example.com/a.tar.gz", SHA256: "abc", Size: 10},
		},
	}
	cmd := raftstore.PutModule(spec)
	if got := cmd.Needs(); got != domain.ProtocolRuntimeModuleCluster {
		t.Fatalf("PutModule(github runtime).Needs() = %d, want %d", got, domain.ProtocolRuntimeModuleCluster)
	}
	localCmd := raftstore.PutModule(domain.ModuleSpec{Name: "rt-clickhouse", Version: "0.2.0", Wanted: true, Kind: domain.ModuleKindRuntime, Source: domain.SourceLocal})
	if got := localCmd.Needs(); got != domain.ProtocolRuntimeModules {
		t.Fatalf("PutModule(local runtime).Needs() = %d, want %d", got, domain.ProtocolRuntimeModules)
	}

	f := raftstore.NewFSM()
	apply(t, f, cmd)
	spec.Assets["amd64"] = domain.ModuleAssetSpec{Name: "mutated"}
	if f.State().Modules["rt-clickhouse"].Assets["amd64"].Name != "a.tar.gz" {
		t.Fatal("FSM shares Assets map with command")
	}
	st := f.State()
	st.Modules["rt-clickhouse"].Assets["amd64"] = domain.ModuleAssetSpec{Name: "mutated-state"}
	if f.State().Modules["rt-clickhouse"].Assets["amd64"].Name != "a.tar.gz" {
		t.Fatal("State() shares Assets map with FSM")
	}
}

func TestFSM_MariaDBコマンドはプロトコル36を要求する(t *testing.T) {
	if raftstore.Protocol < domain.ProtocolMariaDB || domain.ProtocolMariaDB != 36 {
		t.Fatalf("raftstore.Protocol = %d, ProtocolMariaDB = %d", raftstore.Protocol, domain.ProtocolMariaDB)
	}
	mdb := domain.RuntimeRef{Engine: domain.MariaDB, Version: "10.11.20"}
	my84 := domain.RuntimeRef{Engine: domain.MySQL, Version: "8.4.13"}

	for _, cmd := range []raftstore.Command{
		raftstore.AddRuntime(mdb),
		raftstore.RemoveRuntime(mdb),
		raftstore.PutRuntimeArtifacts(mdb, "amd64", []domain.Artifact{{Ref: mdb, URL: "https://example.invalid/m.tar.gz", SHA256: "00", Size: 1}}),
		raftstore.PutRuntimeArtifacts(my84, "amd64", []domain.Artifact{{Ref: mdb, URL: "https://example.invalid/m.tar.gz", SHA256: "00", Size: 1}}),
		raftstore.DeleteRuntimeArtifacts(mdb),
		raftstore.InsertBase(domain.Base{Name: name("mdbbase"), Runtime: mdb}),
		raftstore.PutBase(domain.Base{Name: name("mdbbase"), Runtime: mdb}),
		raftstore.InsertBranch(domain.Branch{Name: name("mdbbr"), Base: name("mdbbase"), Runtime: mdb}),
		raftstore.PutBranch(domain.Branch{Name: name("mdbbr"), Base: name("mdbbase"), Runtime: mdb}),
		raftstore.InsertBranch(domain.Branch{Name: name("mdbfork"), Base: name("mdbbase"), Runtime: my84, ForkRuntime: mdb, ParentBranch: name("mdbbr")}),
	} {
		if got := cmd.Needs(); got != domain.ProtocolMariaDB {
			t.Errorf("%s (mariadb) Needs() = %d, want %d", cmd.Op, got, domain.ProtocolMariaDB)
		}
	}

	if got := raftstore.AddRuntime(my84).Needs(); got >= domain.ProtocolMariaDB {
		t.Errorf("AddRuntime(mysql) Needs() = %d, should stay below %d", got, domain.ProtocolMariaDB)
	}
	if got := raftstore.PutRuntimeArtifacts(my84, "amd64", []domain.Artifact{{Ref: my84}}).Needs(); got != domain.ProtocolRuntimeArtifacts {
		t.Errorf("PutRuntimeArtifacts(mysql) Needs() = %d, want %d", got, domain.ProtocolRuntimeArtifacts)
	}
}

func TestFSM_席の台帳は人ごとに最終ログイン日を持ち古い行を落とす(t *testing.T) {
	f := raftstore.NewFSM()
	apply(t, f, raftstore.TouchSeat("alice", "2026-08-01"))
	apply(t, f, raftstore.TouchSeat("bob", "2026-11-30"))
	apply(t, f, raftstore.TouchSeat("alice", "2026-12-01")) // a later day replaces
	apply(t, f, raftstore.TouchSeat("alice", "2026-11-01")) // an earlier day (another node's clock) does not
	got := f.State().Settings[domain.SeatScope]
	if got["alice"] != "2026-12-01" || got["bob"] != "2026-11-30" {
		t.Fatalf("seats = %v", got)
	}
	// A row older than SeatRetentionDays before the newest day is dropped.
	apply(t, f, raftstore.TouchSeat("carol", "2026-12-01"))
	apply(t, f, raftstore.TouchSeat("dave", "2027-03-15"))
	apply(t, f, raftstore.TouchSeat("erin", "2027-03-16"))
	got = f.State().Settings[domain.SeatScope]
	if _, ok := got["alice"]; ok || got["dave"] != "2027-03-15" || got["erin"] != "2027-03-16" {
		t.Errorf("old rows stay: %v", got)
	}
}

func TestFSM_時計が大きく進んだ節の記録は他の人の行を落とさない(t *testing.T) {
	f := raftstore.NewFSM()
	apply(t, f, raftstore.TouchSeat("alice", "2026-12-01"))
	apply(t, f, raftstore.TouchSeat("bob", "2030-01-01")) // a wrong clock
	got := f.State().Settings[domain.SeatScope]
	if got["alice"] != "2026-12-01" || got["bob"] != "2030-01-01" {
		t.Errorf("alice must stay: %v", got)
	}
}

func TestCommand_席の記録は名前と日付のないものを断る(t *testing.T) {
	for _, c := range []raftstore.Command{raftstore.TouchSeat("", "2026-12-01"), raftstore.TouchSeat("alice", ""), raftstore.TouchSeat("alice", "garbage")} {
		f := raftstore.NewFSM()
		if res := f.Apply(&raft.Log{Data: mustEncode(c)}); res == nil {
			t.Errorf("%+v: want an error", c)
		}
		if len(f.State().Settings[domain.SeatScope]) != 0 {
			t.Errorf("%+v: recorded", c)
		}
	}
	if n := (raftstore.TouchSeat("alice", "2026-12-01")).Needs(); n != domain.ProtocolSeats || raftstore.Protocol < domain.ProtocolSeats {
		t.Errorf("touch_seat needs %d, Protocol %d", n, raftstore.Protocol)
	}
}

func TestFSM_以前の版が書いた試用の開始は読み飛ばして何も変えない(t *testing.T) {
	f := raftstore.NewFSM()
	if res := f.Apply(&raft.Log{Data: []byte(`{"op":"start_trial","name":"2026-11-10T12:00:00Z"}`)}); res != nil {
		t.Fatalf("apply: %v", res)
	}
	if len(f.State().Settings) != 0 {
		t.Errorf("settings = %v", f.State().Settings)
	}
}

func TestFSM_revoke_principal_tunnelsはProtocol40を要求しOnApplyを呼ぶ(t *testing.T) {
	cmd := raftstore.RevokePrincipalTunnels("user:alice@example.com", "user_disabled")
	if got := cmd.Needs(); got != domain.ProtocolTunnelRevocation {
		t.Fatalf("Needs() = %d, want %d", got, domain.ProtocolTunnelRevocation)
	}
	if raftstore.Protocol < domain.ProtocolTunnelRevocation {
		t.Fatalf("Protocol = %d, want >= %d", raftstore.Protocol, domain.ProtocolTunnelRevocation)
	}
	f := raftstore.NewFSM()
	var seen []raftstore.Command
	f.OnApply = func(c raftstore.Command) { seen = append(seen, c) }
	apply(t, f, cmd)
	if len(seen) != 1 || seen[0].Op != "revoke_principal_tunnels" || seen[0].Name != "user:alice@example.com" || seen[0].Key != "user_disabled" {
		t.Fatalf("seen = %+v", seen)
	}
	if _, ok := f.Apply(&raft.Log{Data: []byte(`{"op":"revoke_principal_tunnels"}`)}).(error); !ok {
		t.Error("revoke_principal_tunnels without owner id must fail")
	}
}
