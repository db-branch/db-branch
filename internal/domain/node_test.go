package domain_test

import (
	"testing"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
)

func TestNode_一定時間連絡がなければ停止とみなす(t *testing.T) {
	n := domain.Node{LastSeen: now}
	if n.Down(now.Add(29*time.Second), 30*time.Second) {
		t.Error("29s: should be up")
	}
	if !n.Down(now.Add(31*time.Second), 30*time.Second) {
		t.Error("31s: should be down")
	}
}

func TestClusterProtocol_全ノードが話せる一番低い版(t *testing.T) {
	if got := domain.ClusterProtocol(nil, 4); got != 4 {
		t.Errorf("no members yet: %d", got)
	}
	nodes := []domain.Node{{Protocol: 4}, {Protocol: 3}, {Protocol: 4}}
	if got := domain.ClusterProtocol(nodes, 4); got != 3 {
		t.Errorf("mixed: %d", got)
	}
	if got := domain.ClusterProtocol(append(nodes, domain.Node{}), 4); got != 1 {
		t.Errorf("a node from before protocols: %d", got)
	}
}

func TestNode_RuntimeModulesでロード済みランタイムエンジンとバージョンを判定できる(t *testing.T) {
	n := domain.Node{
		Name:           "n1",
		RuntimeModules: []string{"rt-clickhouse 0.2.0", "rt-broken"},
	}
	if !n.HasRuntimeModule("clickhouse") {
		t.Error("expected clickhouse runtime module to be reported as loaded")
	}
	if got := n.RuntimeModuleVersion("clickhouse"); got != "0.2.0" {
		t.Errorf("RuntimeModuleVersion(clickhouse) = %q, want 0.2.0", got)
	}
	if n.HasRuntimeModule("mongodb") {
		t.Error("mongodb is not loaded")
	}
	if !n.HasRuntimeModule(domain.MySQL) || !n.HasRuntimeModule(domain.MariaDB) || !n.HasRuntimeModule(domain.Postgres) {
		t.Error("built-in engines must always be hosted by every node")
	}
	// Pre-protocol-35 (0.4.5 proto 33 / PG-EXT proto 34) nodes do not report RuntimeModules,
	// so mixed-cluster APT/local runtime modules must still consider them eligible.
	for _, proto := range []int{domain.ProtocolRuntimeArtifacts, domain.ProtocolRuntimeExtensions} {
		old := domain.Node{Name: "old", Protocol: proto}
		if !old.HasRuntimeModule("clickhouse") {
			t.Errorf("protocol %d node should not be rejected for missing unreported RuntimeModules", proto)
		}
	}
	newNoMod := domain.Node{Name: "new", Protocol: domain.ProtocolRuntimeModuleCluster}
	if newNoMod.HasRuntimeModule("clickhouse") {
		t.Error("protocol 35 node without runtime module loaded must return false")
	}
}
