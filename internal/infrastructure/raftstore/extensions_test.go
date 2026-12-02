package raftstore_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/raftstore"
	"github.com/hashicorp/raft"
)

func TestRuntimeExtensions_FSM状態管理とディープコピーとスナップショット復元(t *testing.T) {
	if raftstore.Protocol < domain.ProtocolRuntimeExtensions {
		t.Fatalf("Protocol = %d, below ProtocolRuntimeExtensions (%d)", raftstore.Protocol, domain.ProtocolRuntimeExtensions)
	}

	ref := domain.RuntimeRef{Engine: domain.Postgres, Version: "18.7"}
	ext := domain.InstalledExtension{
		Name:        "pgvector",
		Version:     "0.8.2",
		SQLNames:    []string{"vector"},
		PreloadLibs: []string{"vector"},
	}
	arts := []domain.Artifact{{URL: "https://apt.postgresql.org/vec.deb", SHA256: "sha1", Size: 99, Arch: "amd64"}}

	for _, cmd := range []raftstore.Command{
		raftstore.AddRuntimeExtension(ref, ext),
		raftstore.RemoveRuntimeExtension(ref, "pgvector"),
		raftstore.PutRuntimeExtensionArtifacts(ref, "pgvector", "amd64/ubuntu-24.04", arts),
		raftstore.DeleteRuntimeExtensionArtifacts(ref, "pgvector"),
	} {
		if cmd.Needs() != domain.ProtocolRuntimeExtensions {
			t.Fatalf("%s Needs() = %d, want %d", cmd.Op, cmd.Needs(), domain.ProtocolRuntimeExtensions)
		}
	}

	f := raftstore.NewFSM()
	apply := func(c raftstore.Command) any {
		b, err := c.Encode()
		if err != nil {
			t.Fatal(err)
		}
		return f.Apply(&raft.Log{Data: b})
	}

	if resp := apply(raftstore.AddRuntime(ref)); resp != nil {
		t.Fatalf("AddRuntime: %v", resp)
	}
	if resp := apply(raftstore.AddRuntimeExtension(ref, ext)); resp != nil {
		t.Fatalf("AddRuntimeExtension: %v", resp)
	}
	if resp := apply(raftstore.PutRuntimeExtensionArtifacts(ref, "pgvector", "amd64/ubuntu-24.04", arts)); resp != nil {
		t.Fatalf("PutRuntimeExtensionArtifacts: %v", resp)
	}
	if resp := apply(raftstore.PutNode(domain.Node{
		Name:       "n1",
		Protocol:   raftstore.Protocol,
		Extensions: map[string][]domain.InstalledExtension{ref.String(): {ext}},
	})); resp != nil {
		t.Fatalf("PutNode: %v", resp)
	}

	// Incomplete extension commands must fail cleanly.
	for _, bad := range []raftstore.Command{
		{Op: "add_runtime_extension", Name: "postgres@18.7"},
		{Op: "remove_runtime_extension", Name: "postgres@18.7"},
		{Op: "put_runtime_extension_artifacts", Name: "postgres@18.7", Key: "pgvector"},
		{Op: "delete_runtime_extension_artifacts", Name: "postgres@18.7"},
	} {
		if resp := apply(bad); resp == nil {
			t.Fatalf("expected error for incomplete command %+v", bad)
		}
	}

	// State() returns deep copies.
	st := f.State()
	st.RuntimeExtensions["postgres@18.7"]["pgvector"].SQLNames[0] = "mutated"
	st.RuntimeExtensionArtifacts["postgres@18.7"]["pgvector"]["amd64/ubuntu-24.04"][0].URL = "mutated"
	st.Nodes["n1"].Extensions["postgres@18.7"][0].Name = "mutated"
	st2 := f.State()
	if st2.RuntimeExtensions["postgres@18.7"]["pgvector"].SQLNames[0] != "vector" {
		t.Fatal("State() shares RuntimeExtensions slice")
	}
	if st2.RuntimeExtensionArtifacts["postgres@18.7"]["pgvector"]["amd64/ubuntu-24.04"][0].URL != "https://apt.postgresql.org/vec.deb" {
		t.Fatal("State() shares RuntimeExtensionArtifacts slice")
	}
	if st2.Nodes["n1"].Extensions["postgres@18.7"][0].Name != "pgvector" {
		t.Fatal("State() shares Node.Extensions slice")
	}

	// Snapshot/Restore preserves RuntimeExtensions & RuntimeExtensionArtifacts.
	snap, err := f.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	sink := &memSink{}
	if err := snap.Persist(sink); err != nil {
		t.Fatal(err)
	}
	g := raftstore.NewFSM()
	if err := g.Restore(ioNopCloser{&sink.buf}); err != nil {
		t.Fatal(err)
	}
	gst := g.State()
	if gst.RuntimeExtensions["postgres@18.7"]["pgvector"].Version != "0.8.2" {
		t.Fatalf("restored RuntimeExtensions = %+v", gst.RuntimeExtensions)
	}
	if len(gst.RuntimeExtensionArtifacts["postgres@18.7"]["pgvector"]["amd64/ubuntu-24.04"]) != 1 {
		t.Fatalf("restored RuntimeExtensionArtifacts = %+v", gst.RuntimeExtensionArtifacts)
	}

	// DeleteRuntimeExtensionArtifacts, RemoveRuntimeExtension, RemoveRuntime cascade cleanly.
	apply(raftstore.DeleteRuntimeExtensionArtifacts(ref, "pgvector"))
	if len(f.State().RuntimeExtensionArtifacts["postgres@18.7"]["pgvector"]) != 0 {
		t.Fatalf("after DeleteRuntimeExtensionArtifacts = %+v", f.State().RuntimeExtensionArtifacts)
	}
	apply(raftstore.PutRuntimeExtensionArtifacts(ref, "pgvector", "amd64/ubuntu-24.04", arts))
	apply(raftstore.RemoveRuntimeExtension(ref, "pgvector"))
	if _, ok := f.State().RuntimeExtensions["postgres@18.7"]["pgvector"]; ok {
		t.Fatal("after RemoveRuntimeExtension, still present")
	}
	if _, ok := f.State().RuntimeExtensionArtifacts["postgres@18.7"]["pgvector"]; ok {
		t.Fatal("after RemoveRuntimeExtension, artifacts still present")
	}
	apply(raftstore.AddRuntimeExtension(ref, ext))
	apply(raftstore.PutRuntimeExtensionArtifacts(ref, "pgvector", "amd64/ubuntu-24.04", arts))
	apply(raftstore.RemoveRuntime(ref))
	if _, ok := f.State().RuntimeExtensions["postgres@18.7"]; ok {
		t.Fatal("RemoveRuntime leaked RuntimeExtensions")
	}
	if _, ok := f.State().RuntimeExtensionArtifacts["postgres@18.7"]; ok {
		t.Fatal("RemoveRuntime leaked RuntimeExtensionArtifacts")
	}
}

type memSink struct{ buf bytes.Buffer }

func (m *memSink) Write(p []byte) (int, error) { return m.buf.Write(p) }
func (m *memSink) Close() error                { return nil }
func (m *memSink) ID() string                  { return "mem" }
func (m *memSink) Cancel() error               { return nil }

type ioNopCloser struct{ *bytes.Buffer }

func (ioNopCloser) Close() error { return nil }

func TestStoreExtensions_クラスタ同期とプロトコル34チェックとバックアップ復元(t *testing.T) {
	ctx := context.Background()
	l := newCluster(t, 1).leader(t)

	pg18 := domain.RuntimeRef{Engine: domain.Postgres, Version: "18.7"}
	ext := domain.InstalledExtension{Name: "pgvector", Version: "0.8.2", SQLNames: []string{"vector"}}
	arts := []domain.Artifact{{URL: "https://apt.postgresql.org/vec.deb", SHA256: "sha1", Size: 10, Arch: "amd64"}}

	if err := l.PutNode(ctx, domain.Node{Name: "n1", Protocol: raftstore.Protocol}); err != nil {
		t.Fatal(err)
	}
	if err := l.AddRuntime(ctx, pg18); err != nil {
		t.Fatal(err)
	}
	if err := l.PutRuntimeExtensionArtifacts(ctx, pg18, "pgvector", "amd64/ubuntu-24.04", arts); err != nil {
		t.Fatalf("PutRuntimeExtensionArtifacts: %v", err)
	}
	if err := l.AddRuntimeExtension(ctx, pg18, ext); err != nil {
		t.Fatalf("AddRuntimeExtension: %v", err)
	}

	gotExts := l.RuntimeExtensions(pg18)
	if len(gotExts) != 1 || gotExts[0].Name != "pgvector" {
		t.Fatalf("RuntimeExtensions = %+v", gotExts)
	}
	if gotArts, ok := l.RuntimeExtensionArtifacts(pg18, "pgvector", "amd64/ubuntu-24.04"); !ok || len(gotArts) != 1 || gotArts[0].SHA256 != "sha1" {
		t.Fatalf("RuntimeExtensionArtifacts exact = (%+v, %v)", gotArts, ok)
	}
	// Bare arch fallback.
	_ = l.PutRuntimeExtensionArtifacts(ctx, pg18, "pg_cron", "amd64", arts)
	if gotArts, ok := l.RuntimeExtensionArtifacts(pg18, "pg_cron", "amd64/ubuntu-26.04"); !ok || len(gotArts) != 1 {
		t.Fatalf("RuntimeExtensionArtifacts fallback = (%+v, %v)", gotArts, ok)
	}
	if _, ok := l.RuntimeExtensionArtifacts(pg18, "unknown", "amd64/ubuntu-24.04"); ok {
		t.Fatal("expected miss for unknown extension")
	}

	// Backup & Restore roundtrip.
	var backup bytes.Buffer
	if err := l.WriteBackup(&backup, "n1", time.Now()); err != nil {
		t.Fatalf("WriteBackup: %v", err)
	}
	dst := newCluster(t, 1).leader(t)
	_ = dst.PutNode(ctx, domain.Node{Name: "n1", Protocol: raftstore.Protocol})
	sum, err := dst.RestoreBackup(ctx, &backup)
	if err != nil {
		t.Fatalf("RestoreBackup: %v", err)
	}
	if sum.Runtimes != 1 || len(dst.RuntimeExtensions(pg18)) != 1 {
		t.Fatalf("restored = (%+v, exts=%+v)", sum, dst.RuntimeExtensions(pg18))
	}
	if gotArts, ok := dst.RuntimeExtensionArtifacts(pg18, "pgvector", "amd64/ubuntu-24.04"); !ok || len(gotArts) != 1 {
		t.Fatalf("restored artifacts = (%+v, %v)", gotArts, ok)
	}

	// Delete & Remove.
	if err := l.DeleteRuntimeExtensionArtifacts(ctx, pg18, "pg_cron"); err != nil {
		t.Fatal(err)
	}
	if err := l.RemoveRuntimeExtension(ctx, pg18, "pgvector"); err != nil {
		t.Fatal(err)
	}
	if got := l.RuntimeExtensions(pg18); len(got) != 0 {
		t.Fatalf("after RemoveRuntimeExtension = %+v", got)
	}

	// Mixed-protocol node at ProtocolRuntimeArtifacts (33) blocks extension writes with ErrClusterUpgrading.
	_ = l.PutNode(ctx, domain.Node{Name: "old", Protocol: domain.ProtocolRuntimeArtifacts})
	if err := l.AddRuntimeExtension(ctx, pg18, ext); !errors.Is(err, domain.ErrClusterUpgrading) {
		t.Fatalf("AddRuntimeExtension on protocol 33 cluster = %v, want ErrClusterUpgrading", err)
	}
	if err := l.PutRuntimeExtensionArtifacts(ctx, pg18, "pgvector", "amd64/ubuntu-24.04", arts); !errors.Is(err, domain.ErrClusterUpgrading) {
		t.Fatalf("PutRuntimeExtensionArtifacts on protocol 33 cluster = %v, want ErrClusterUpgrading", err)
	}
	_ = json.RawMessage(`{}`)
}
