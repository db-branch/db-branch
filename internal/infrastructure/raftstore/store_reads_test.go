package raftstore_test

import (
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/raft"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/raftstore"
	"github.com/db-branch/db-branch/internal/usecase/auth"
	"github.com/db-branch/db-branch/internal/usecase/operation"
)

func TestStore_単一読み取りメソッドがディープコピーを返し書き換えても元が変わらずraceも起きない(t *testing.T) {
	c := newCluster(t, 1)
	l := c.leader(t)

	if ops, err := l.ListOperations(ctx); err != nil || len(ops) != 0 {
		t.Fatalf("ListOperations(empty) = (%v, %v)", ops, err)
	}
	if exts := l.RuntimeExtensions(domain.RuntimeRef{Engine: domain.Postgres, Version: "18.7"}); len(exts) != 0 {
		t.Fatalf("RuntimeExtensions(empty) = %v", exts)
	}
	if codes, err := l.ListOAuthCodes(ctx); err != nil || len(codes) != 0 || codes == nil {
		t.Fatalf("ListOAuthCodes(empty) = (%#v, %v)", codes, err)
	}
	if clients, err := l.ListOAuthClients(ctx); err != nil || len(clients) != 0 || clients == nil {
		t.Fatalf("ListOAuthClients(empty) = (%#v, %v)", clients, err)
	}
	if grants, err := l.ListOAuthGrants(ctx); err != nil || len(grants) != 0 || grants == nil {
		t.Fatalf("ListOAuthGrants(empty) = (%#v, %v)", grants, err)
	}
	if _, err := l.GetOAuthClient(ctx, "missing"); err == nil {
		t.Fatal("GetOAuthClient(missing): want error")
	}
	if _, err := l.GetOAuthGrant(ctx, "missing"); err == nil {
		t.Fatal("GetOAuthGrant(missing): want error")
	}

	now := time.Unix(1000, 0).UTC()
	maxBr := 2
	idle := 10 * time.Minute
	repNodes := []string{"node0"}
	if err := l.PutBase(ctx, domain.Base{
		Name:   name("prod"),
		Node:   "node0",
		Status: domain.BaseReady,
		Snapshots: []domain.BaseSnapshot{{
			Name: "s1",
			Mask: &domain.MaskInfo{Source: name("src"), SourceSnapshot: "s0", Masker: "m1", RulesSHA256: "abc"},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := l.AddReplica(ctx, name("prod"), "s1", "node1"); err != nil {
		t.Fatal(err)
	}
	if err := l.SetBaseReplicaNodes(ctx, name("prod"), &repNodes); err != nil {
		t.Fatal(err)
	}
	if err := l.SetBaseAnonymous(ctx, name("prod"), domain.AnonymousLimits{MaxBranches: &maxBr, MaxTTL: time.Hour}); err != nil {
		t.Fatal(err)
	}
	if err := l.SetBaseIdlePause(ctx, name("prod"), &idle); err != nil {
		t.Fatal(err)
	}
	if err := l.PutBranch(ctx, domain.Branch{
		Name:            name("b1"),
		Base:            name("prod"),
		Status:          domain.BranchReady,
		ExpiresAt:       &now,
		IdlePause:       &idle,
		LastConnectedAt: &now,
		ResetAt:         &now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := l.PutNode(ctx, domain.Node{
		Name:           "node0",
		Address:        l.APIAddress(),
		Protocol:       raftstore.Protocol,
		Usage:          map[string]domain.Usage{"b1": {Used: 42}},
		BaseUsage:      map[string]domain.Usage{"prod": {Used: 84}},
		BranchAccess:   map[string]time.Time{"b1": now},
		Runtimes:       []string{"postgres@18.7"},
		Modules:        []string{"audit 1.0"},
		RuntimeModules: []string{"rt-mongo 1.0"},
		Metrics:        &domain.Metrics{CPU: 5.5},
		ModuleProblems: map[string]string{"audit": "ok"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := l.SetJoinToken(ctx, "jh1", now); err != nil {
		t.Fatal(err)
	}
	if err := l.PutOperation(ctx, operation.Operation{
		ID:         "op1",
		Kind:       "branch.create",
		State:      operation.Succeeded,
		FinishedAt: &now,
		Result:     json.RawMessage(`{"x":1}`),
	}); err != nil {
		t.Fatal(err)
	}
	if err := l.PutUser(ctx, domain.User{ID: "u1", Salt: []byte{1}, Hash: []byte{2}}); err != nil {
		t.Fatal(err)
	}
	if err := (raftstore.AdminStore{Store: l}).Save(auth.Credentials{
		Salt: []byte{3}, Hash: []byte{4}, SessionKey: []byte{5}, Generation: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := l.PutModuleData(ctx, "audit", "k1", []byte("v1")); err != nil {
		t.Fatal(err)
	}
	if err := l.PutSettings(ctx, "core", map[string]string{"a": "1"}); err != nil {
		t.Fatal(err)
	}
	if err := l.PutOAuthClient(ctx, domain.OAuthClient{ID: "oc1", RedirectURIs: []string{"http://localhost"}}); err != nil {
		t.Fatal(err)
	}
	if err := l.PutOAuthGrant(ctx, domain.OAuthGrant{ID: "og1", OwnerRoles: []string{"dev"}}); err != nil {
		t.Fatal(err)
	}

	if l.NodeCount() != 1 {
		t.Fatalf("NodeCount() = %d, want 1", l.NodeCount())
	}
	if addr, ok := l.NodeAddress("node0"); !ok || addr != l.APIAddress() {
		t.Fatalf("NodeAddress = (%q, %v)", addr, ok)
	}
	if l.JoinSecretExpiresAt() != now.Unix() {
		t.Fatalf("JoinSecretExpiresAt = %d, want %d", l.JoinSecretExpiresAt(), now.Unix())
	}

	// Mutate copies returned by Store and ensure stored state is untouched.
	gotBase, err := l.GetBase(ctx, name("prod"))
	if err != nil {
		t.Fatal(err)
	}
	gotBase.Snapshots[0].Mask.Masker = "mutated"
	gotBase.Replicas["s1"][0] = "mutated"
	*gotBase.IdlePause = time.Second
	if again, _ := l.GetBase(ctx, name("prod")); again.Snapshots[0].Mask.Masker != "m1" ||
		again.Replicas["s1"][0] != "node1" || *again.IdlePause != 10*time.Minute {
		t.Fatal("Store.GetBase shared mutable state")
	}

	gotNode, ok := l.GetNode("node0")
	if !ok {
		t.Fatal("GetNode(node0): expected true")
	}
	gotNode.Usage["b1"] = domain.Usage{Used: 999}
	gotNode.Metrics.CPU = 99
	if again, _ := l.GetNode("node0"); again.Usage["b1"].Used != 42 || again.Metrics.CPU != 5.5 {
		t.Fatal("Store.GetNode shared mutable state")
	}

	gotCreds, err := (raftstore.AdminStore{Store: l}).Load()
	if err != nil {
		t.Fatal(err)
	}
	gotCreds.Salt[0] = 99
	gotCreds.Hash[0] = 99
	gotCreds.SessionKey[0] = 99
	if again, _ := (raftstore.AdminStore{Store: l}).Load(); again.Salt[0] != 3 || again.Hash[0] != 4 || again.SessionKey[0] != 5 {
		t.Fatal("AdminStore.Load shared mutable state")
	}

	md, err := l.ListModuleData(ctx, "audit")
	if err != nil {
		t.Fatal(err)
	}
	md["k1"][0] = 'X'
	if again, _ := l.ListModuleData(ctx, "audit"); string(again["k1"]) != "v1" {
		t.Fatal("Store.ListModuleData shared mutable state")
	}

	// Concurrent reads and writes under -race.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_, _ = l.GetBase(ctx, name("prod"))
				_, _ = l.GetBranch(ctx, name("b1"))
				_, _ = l.GetOperation(ctx, "op1")
				_, _ = l.GetUser(ctx, "u1")
				_, _ = l.GetNode("node0")
				_ = l.ClusterProtocol()
				_, _ = l.GetOAuthClient(ctx, "oc1")
				_, _ = l.GetOAuthGrant(ctx, "og1")
				if j%5 == 0 {
					_ = l.PutSettings(ctx, "core", map[string]string{"a": fmt.Sprintf("%d-%d", id, j)})
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestStore_3ノードでブランチ作成削除とリーダー交代後の読み取りが一致する(t *testing.T) {
	c := newCluster(t, 3)
	c.registerNodes(t)
	l := c.leader(t)

	if err := l.PutBase(ctx, domain.Base{Name: name("prod"), Node: "node0", Status: domain.BaseReady}); err != nil {
		t.Fatal(err)
	}
	if err := l.PutBranch(ctx, domain.Branch{Name: name("b1"), Base: name("prod"), Node: "node0", Status: domain.BranchReady, User: "u", Password: "pw"}); err != nil {
		t.Fatal(err)
	}

	// Transfer leadership to another node and verify reads on new leader and followers.
	if err := l.TransferLeadership(); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return !l.IsLeader() })
	newLeader := c.leader(t)

	for _, s := range c.stores {
		eventually(t, func() bool {
			br, err := s.GetBranch(ctx, name("b1"))
			return err == nil && br.Status == domain.BranchReady
		})
	}

	if err := newLeader.DeleteBranch(ctx, name("b1")); err != nil {
		t.Fatal(err)
	}
	for _, s := range c.stores {
		eventually(t, func() bool {
			_, err := s.GetBranch(ctx, name("b1"))
			return err != nil
		})
	}
}

func setupBenchFSM(b *testing.B, numBranches int) *raftstore.FSM {
	b.Helper()
	f := raftstore.NewFSM()
	applyBench := func(c raftstore.Command) {
		data, err := c.Encode()
		if err != nil {
			b.Fatal(err)
		}
		if res := f.Apply(&raft.Log{Data: data}); res != nil {
			if err, ok := res.(error); ok {
				b.Fatal(err)
			}
		}
	}
	for i := 0; i < 20; i++ {
		bname, _ := domain.ParseName(fmt.Sprintf("base-%02d", i))
		applyBench(raftstore.PutBase(domain.Base{
			Name:      bname,
			Node:      "node0",
			Status:    domain.BaseReady,
			Snapshots: []domain.BaseSnapshot{{Name: "s1"}, {Name: "s2"}},
		}))
		applyBench(raftstore.AddReplica(bname, "s1", "node1"))
	}
	for i := 0; i < 5; i++ {
		applyBench(raftstore.PutNode(domain.Node{
			Name:           fmt.Sprintf("node%d", i),
			Address:        fmt.Sprintf("10.0.0.%d:7070", i+1),
			Protocol:       raftstore.Protocol,
			Usage:          map[string]domain.Usage{"branch-0001": {Used: 1024}},
			Runtimes:       []string{"postgres@18.7", "mysql@8.4.13"},
			RuntimeModules: []string{"rt-mongo 1.0"},
		}))
	}
	for i := 0; i < numBranches; i++ {
		brName, _ := domain.ParseName(fmt.Sprintf("branch-%04d", i))
		baseName, _ := domain.ParseName(fmt.Sprintf("base-%02d", i%20))
		applyBench(raftstore.PutBranch(domain.Branch{
			Name:     brName,
			Base:     baseName,
			Snapshot: "s1",
			Node:     "node0",
			Status:   domain.BranchReady,
			User:     "u",
			Password: "pw",
		}))
	}
	for i := 0; i < 50; i++ {
		applyBench(raftstore.PutUser(domain.User{
			ID:   fmt.Sprintf("user:u%02d@example.com", i),
			Salt: []byte("12345678"),
			Hash: []byte("hashhashhashhash"),
		}))
	}
	b.ResetTimer()
	return f
}

func BenchmarkFSM_1000Branches_FullStateBranchRead(b *testing.B) {
	f := setupBenchFSM(b, 1000)
	for b.Loop() {
		br, ok := f.State().Branches["branch-0500"]
		if !ok || br.Name.String() != "branch-0500" {
			b.Fatal("branch missing")
		}
	}
}

func BenchmarkFSM_1000Branches_SingleBranchRead(b *testing.B) {
	f := setupBenchFSM(b, 1000)
	for b.Loop() {
		br, ok := f.Branch("branch-0500")
		if !ok || br.Name.String() != "branch-0500" {
			b.Fatal("branch missing")
		}
	}
}

func BenchmarkFSM_1000Branches_FullStateBaseRead(b *testing.B) {
	f := setupBenchFSM(b, 1000)
	for b.Loop() {
		bs, ok := f.State().Bases["base-10"]
		if !ok || bs.Name.String() != "base-10" {
			b.Fatal("base missing")
		}
	}
}

func BenchmarkFSM_1000Branches_SingleBaseRead(b *testing.B) {
	f := setupBenchFSM(b, 1000)
	for b.Loop() {
		bs, ok := f.Base("base-10")
		if !ok || bs.Name.String() != "base-10" {
			b.Fatal("base missing")
		}
	}
}

func BenchmarkFSM_1000Branches_FullStateClusterProtocol(b *testing.B) {
	f := setupBenchFSM(b, 1000)
	for b.Loop() {
		var nodes []domain.Node
		for _, n := range f.State().Nodes {
			nodes = append(nodes, n)
		}
		if p := min(domain.ClusterProtocol(nodes, raftstore.Protocol), raftstore.Protocol); p != raftstore.Protocol {
			b.Fatalf("protocol = %d", p)
		}
	}
}

func BenchmarkFSM_1000Branches_SingleClusterProtocol(b *testing.B) {
	f := setupBenchFSM(b, 1000)
	for b.Loop() {
		if p := f.ClusterProtocol(raftstore.Protocol); p != raftstore.Protocol {
			b.Fatalf("protocol = %d", p)
		}
	}
}
