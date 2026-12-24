package raftstore_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/infrastructure/raftstore"
	"github.com/db-branch/db-branch/internal/usecase/auth"
	"github.com/db-branch/db-branch/internal/usecase/operation"
)

func TestFSM_単一および部分読み取りが全型のディープコピーを返し書き換えても元が変わらない(t *testing.T) {
	f := raftstore.NewFSM()

	// Empty state checks.
	if _, ok := f.Base("missing"); ok {
		t.Fatal("Base(missing): expected false")
	}
	if _, ok := f.Branch("missing"); ok {
		t.Fatal("Branch(missing): expected false")
	}
	if _, ok := f.Node("missing"); ok {
		t.Fatal("Node(missing): expected false")
	}
	if _, ok := f.Operation("missing"); ok {
		t.Fatal("Operation(missing): expected false")
	}
	if _, ok := f.Admin(); ok {
		t.Fatal("Admin(empty): expected false")
	}
	if _, ok := f.User("missing"); ok {
		t.Fatal("User(missing): expected false")
	}
	if _, ok := f.BaseRefresh("missing"); ok {
		t.Fatal("BaseRefresh(missing): expected false")
	}
	if _, ok := f.UpdateCheck(); ok {
		t.Fatal("UpdateCheck(empty): expected false")
	}
	if _, ok := f.Rollout(); ok {
		t.Fatal("Rollout(empty): expected false")
	}
	if _, ok := f.OAuthClient("missing"); ok {
		t.Fatal("OAuthClient(missing): expected false")
	}
	if _, ok := f.OAuthCode("missing"); ok {
		t.Fatal("OAuthCode(missing): expected false")
	}
	if _, ok := f.OAuthGrant("missing"); ok {
		t.Fatal("OAuthGrant(missing): expected false")
	}
	if got := f.NodeCount(); got != 0 {
		t.Fatalf("NodeCount(empty) = %d, want 0", got)
	}
	if got := f.ClusterProtocol(41); got != 41 {
		t.Fatalf("ClusterProtocol(empty) = %d, want 41", got)
	}
	if rts := f.Runtimes(); len(rts) != 0 {
		t.Fatalf("Runtimes(empty) = %v", rts)
	}

	// 1. Base (Snapshots + Mask ptr, Replicas map+slice, ReplicaNodes ptr+slice, Anonymous.MaxBranches ptr, IdlePause ptr)
	maxBr := 3
	idle := 15 * time.Minute
	repNodes := []string{"n2"}
	apply(t, f, raftstore.PutBase(domain.Base{
		Name:   name("prod"),
		Node:   "n1",
		Status: domain.BaseReady,
		Snapshots: []domain.BaseSnapshot{{
			Name: "s1",
			Mask: &domain.MaskInfo{Source: name("src"), SourceSnapshot: "s0", Masker: "m1", RulesSHA256: "abc"},
		}},
	}))
	apply(t, f, raftstore.AddReplica(name("prod"), "s1", "n2"))
	apply(t, f, raftstore.SetBaseReplicaNodes(name("prod"), &repNodes))
	apply(t, f, raftstore.SetBaseAnonymous(name("prod"), domain.AnonymousLimits{MaxBranches: &maxBr, MaxTTL: time.Hour}))
	apply(t, f, raftstore.SetBaseIdlePause(name("prod"), &idle))

	gotBase, ok := f.Base("prod")
	if !ok {
		t.Fatal("Base(prod): expected true")
	}
	gotBase.Snapshots[0].Name = "mutated"
	gotBase.Snapshots[0].Mask.Masker = "mutated"
	gotBase.Replicas["s1"][0] = "mutated"
	gotBase.Replicas["extra"] = []string{"x"}
	(*gotBase.ReplicaNodes)[0] = "mutated"
	*gotBase.Anonymous.MaxBranches = 99
	*gotBase.IdlePause = time.Second

	bases := f.Bases()
	if len(bases) != 1 {
		t.Fatalf("Bases() len = %d, want 1", len(bases))
	}
	bases[0].Snapshots[0].Mask.RulesSHA256 = "mutated"
	bases[0].Replicas["s1"][0] = "mutated2"

	againBase, _ := f.Base("prod")
	if againBase.Snapshots[0].Name != "s1" || againBase.Snapshots[0].Mask.Masker != "m1" ||
		againBase.Snapshots[0].Mask.RulesSHA256 != "abc" || againBase.Replicas["s1"][0] != "n2" ||
		len(againBase.Replicas) != 1 || (*againBase.ReplicaNodes)[0] != "n2" ||
		*againBase.Anonymous.MaxBranches != 3 || *againBase.IdlePause != 15*time.Minute {
		t.Fatalf("Base mutated in FSM: %+v", againBase)
	}

	// 2. Branch (ExpiresAt, IdlePause, LastConnectedAt, ResetAt)
	now := time.Unix(1000, 0).UTC()
	brIdle := 5 * time.Minute
	exp := now.Add(time.Hour)
	lastConn := now.Add(-time.Minute)
	resetAt := now.Add(-2 * time.Minute)
	apply(t, f, raftstore.PutBranch(domain.Branch{
		Name:            name("b1"),
		Base:            name("prod"),
		Status:          domain.BranchReady,
		ExpiresAt:       &exp,
		IdlePause:       &brIdle,
		LastConnectedAt: &lastConn,
		ResetAt:         &resetAt,
	}))
	gotBr, ok := f.Branch("b1")
	if !ok {
		t.Fatal("Branch(b1): expected true")
	}
	*gotBr.ExpiresAt = time.Unix(1, 0)
	*gotBr.IdlePause = time.Nanosecond
	*gotBr.LastConnectedAt = time.Unix(2, 0)
	*gotBr.ResetAt = time.Unix(3, 0)

	branches := f.Branches()
	if len(branches) != 1 {
		t.Fatalf("Branches() len = %d, want 1", len(branches))
	}
	*branches[0].ExpiresAt = time.Unix(4, 0)

	againBr, _ := f.Branch("b1")
	if !againBr.ExpiresAt.Equal(exp) || *againBr.IdlePause != 5*time.Minute ||
		!againBr.LastConnectedAt.Equal(lastConn) || !againBr.ResetAt.Equal(resetAt) {
		t.Fatalf("Branch mutated in FSM: %+v", againBr)
	}

	// 3. Node (Usage, BaseUsage, BranchAccess, Runtimes, Extensions, Modules, RuntimeModules, Metrics, ModuleProblems)
	apply(t, f, raftstore.PutNode(domain.Node{
		Name:           "n1",
		Address:        "10.0.0.1:7070",
		Protocol:       38,
		Usage:          map[string]domain.Usage{"b1": {Used: 100}},
		BaseUsage:      map[string]domain.Usage{"prod": {Used: 200}},
		BranchAccess:   map[string]time.Time{"b1": now},
		Runtimes:       []string{"postgres@18.7"},
		Modules:        []string{"audit 1.0"},
		RuntimeModules: []string{"rt-mongo 1.0"},
		Metrics:        &domain.Metrics{CPU: 12.5},
		ModuleProblems: map[string]string{"audit": "warn"},
		Extensions: map[string][]domain.InstalledExtension{
			"postgres@18.7": {{
				Name:              "pgvector",
				SQLNames:          []string{"vector"},
				PreloadLibs:       []string{"lib1"},
				Files:             []string{"f1"},
				AffectedInstances: []string{"b1"},
			}},
		},
	}))
	apply(t, f, raftstore.PutNode(domain.Node{Name: "n2", Address: "10.0.0.2:7070", Protocol: 0}))
	if got := f.NodeCount(); got != 2 {
		t.Fatalf("NodeCount() = %d, want 2", got)
	}
	if got := f.ClusterProtocol(41); got != 1 {
		t.Fatalf("ClusterProtocol(41) = %d, want 1 (from Protocol 0 node)", got)
	}
	gotNode, ok := f.Node("n1")
	if !ok {
		t.Fatal("Node(n1): expected true")
	}
	gotNode.Usage["b1"] = domain.Usage{Used: 999}
	gotNode.BaseUsage["prod"] = domain.Usage{Used: 999}
	gotNode.BranchAccess["b1"] = time.Unix(1, 0)
	gotNode.Runtimes[0] = "mutated"
	gotNode.Modules[0] = "mutated"
	gotNode.RuntimeModules[0] = "mutated"
	gotNode.Metrics.CPU = 99.9
	gotNode.ModuleProblems["audit"] = "mutated"
	gotNode.Extensions["postgres@18.7"][0].SQLNames[0] = "mutated"
	gotNode.Extensions["postgres@18.7"][0].PreloadLibs[0] = "mutated"
	gotNode.Extensions["postgres@18.7"][0].Files[0] = "mutated"
	gotNode.Extensions["postgres@18.7"][0].AffectedInstances[0] = "mutated"

	nodes := f.Nodes()
	if len(nodes) != 2 {
		t.Fatalf("Nodes() len = %d, want 2", len(nodes))
	}
	for _, nd := range nodes {
		if nd.Name == "n1" {
			nd.Usage["extra"] = domain.Usage{Used: 1}
			nd.Metrics.CPU = 77.7
		}
	}
	againNode, _ := f.Node("n1")
	if againNode.Usage["b1"].Used != 100 || len(againNode.Usage) != 1 ||
		againNode.BaseUsage["prod"].Used != 200 || !againNode.BranchAccess["b1"].Equal(now) ||
		againNode.Runtimes[0] != "postgres@18.7" || againNode.Modules[0] != "audit 1.0" ||
		againNode.RuntimeModules[0] != "rt-mongo 1.0" || againNode.Metrics.CPU != 12.5 ||
		againNode.ModuleProblems["audit"] != "warn" ||
		againNode.Extensions["postgres@18.7"][0].SQLNames[0] != "vector" ||
		againNode.Extensions["postgres@18.7"][0].PreloadLibs[0] != "lib1" ||
		againNode.Extensions["postgres@18.7"][0].Files[0] != "f1" ||
		againNode.Extensions["postgres@18.7"][0].AffectedInstances[0] != "b1" {
		t.Fatalf("Node mutated in FSM: %+v", againNode)
	}

	// 4. Operation (FinishedAt ptr, Result json.RawMessage)
	fin := now.Add(time.Second)
	apply(t, f, raftstore.PutOperation(operation.Operation{
		ID:         "op1",
		Kind:       "branch.create",
		State:      operation.Succeeded,
		FinishedAt: &fin,
		Result:     json.RawMessage(`{"ok":true}`),
	}))
	gotOp, ok := f.Operation("op1")
	if !ok {
		t.Fatal("Operation(op1): expected true")
	}
	*gotOp.FinishedAt = time.Unix(1, 0)
	gotOp.Result[2] = 'X'
	ops := f.Operations()
	if len(ops) != 1 {
		t.Fatalf("Operations() len = %d, want 1", len(ops))
	}
	ops[0].Result[3] = 'Y'
	againOp, _ := f.Operation("op1")
	if !againOp.FinishedAt.Equal(fin) || string(againOp.Result) != `{"ok":true}` {
		t.Fatalf("Operation mutated in FSM: %+v", againOp)
	}

	// 5. Admin (Salt, Hash, SessionKey)
	apply(t, f, raftstore.SetAdmin(auth.Credentials{
		Salt:       []byte{1, 2, 3},
		Hash:       []byte{4, 5, 6},
		SessionKey: []byte{7, 8, 9},
		Generation: 2,
	}))
	gotAdmin, ok := f.Admin()
	if !ok {
		t.Fatal("Admin(): expected true")
	}
	gotAdmin.Salt[0] = 99
	gotAdmin.Hash[0] = 99
	gotAdmin.SessionKey[0] = 99
	againAdmin, _ := f.Admin()
	if againAdmin.Salt[0] != 1 || againAdmin.Hash[0] != 4 || againAdmin.SessionKey[0] != 7 {
		t.Fatalf("Admin mutated in FSM: %+v", againAdmin)
	}

	// 6. JoinSecretHash & JoinSecretExpiresAt
	apply(t, f, raftstore.SetJoinToken("jh1", time.Unix(2000, 0)))
	if f.JoinSecretHash() != "jh1" || f.JoinSecretExpiresAt() != 2000 {
		t.Fatalf("JoinSecret = (%q, %d)", f.JoinSecretHash(), f.JoinSecretExpiresAt())
	}

	// 7. RuntimeArtifacts, RuntimeExtensions, RuntimeExtensionArtifacts, Runtimes
	rt := domain.RuntimeRef{Engine: domain.Postgres, Version: "18.7"}
	apply(t, f, raftstore.AddRuntime(rt))
	apply(t, f, raftstore.PutRuntimeArtifacts(rt, "amd64", []domain.Artifact{{URL: "https://example.com/pg.deb", Arch: "amd64"}}))
	apply(t, f, raftstore.AddRuntimeExtension(rt, domain.InstalledExtension{
		Name:              "pgvector",
		SQLNames:          []string{"vector"},
		PreloadLibs:       []string{"p1"},
		Files:             []string{"f1"},
		AffectedInstances: []string{"b1"},
	}))
	apply(t, f, raftstore.PutRuntimeExtensionArtifacts(rt, "pgvector", "amd64", []domain.Artifact{{URL: "https://example.com/vec.deb", Arch: "amd64"}}))

	if rts := f.Runtimes(); len(rts) != 1 || rts[0] != "postgres@18.7" {
		t.Fatalf("Runtimes() = %v", rts)
	}
	arts, ok := f.RuntimeArtifacts("postgres@18.7", "amd64/ubuntu-24.04")
	if !ok || len(arts) != 1 {
		t.Fatalf("RuntimeArtifacts = (%v, %v)", arts, ok)
	}
	arts[0].URL = "mutated"
	againArts, _ := f.RuntimeArtifacts("postgres@18.7", "amd64")
	if againArts[0].URL != "https://example.com/pg.deb" {
		t.Fatalf("RuntimeArtifacts mutated in FSM: %+v", againArts)
	}
	if _, ok := f.RuntimeArtifacts("postgres@18.7", "arm64/ubuntu-24.04"); ok {
		t.Fatal("RuntimeArtifacts(arm64): expected false")
	}

	exts := f.RuntimeExtensions("postgres@18.7")
	if len(exts) != 1 {
		t.Fatalf("RuntimeExtensions len = %d", len(exts))
	}
	exts[0].SQLNames[0] = "mutated"
	exts[0].PreloadLibs[0] = "mutated"
	exts[0].Files[0] = "mutated"
	exts[0].AffectedInstances[0] = "mutated"
	againExts := f.RuntimeExtensions("postgres@18.7")
	if againExts[0].SQLNames[0] != "vector" || againExts[0].PreloadLibs[0] != "p1" ||
		againExts[0].Files[0] != "f1" || againExts[0].AffectedInstances[0] != "b1" {
		t.Fatalf("RuntimeExtensions mutated in FSM: %+v", againExts)
	}

	extArts, ok := f.RuntimeExtensionArtifacts("postgres@18.7", "pgvector", "amd64/ubuntu-24.04")
	if !ok || len(extArts) != 1 {
		t.Fatalf("RuntimeExtensionArtifacts = (%v, %v)", extArts, ok)
	}
	extArts[0].URL = "mutated"
	againExtArts, _ := f.RuntimeExtensionArtifacts("postgres@18.7", "pgvector", "amd64")
	if againExtArts[0].URL != "https://example.com/vec.deb" {
		t.Fatalf("RuntimeExtensionArtifacts mutated in FSM: %+v", againExtArts)
	}

	// 8. RouteUsers, Modules, Settings, ServiceIDs, ClusterID
	apply(t, f, raftstore.PutRouteUser(domain.RouteUser{Name: "app", Password: "pw"}))
	if !f.HasRouteUser("app") || f.HasRouteUser("missing") || len(f.RouteUsers()) != 1 {
		t.Fatal("RouteUser read mismatch")
	}

	apply(t, f, raftstore.PutModule(domain.ModuleSpec{
		Name:   "rt-clickhouse",
		Kind:   domain.ModuleKindRuntime,
		Source: domain.SourceGitHub,
		Assets: map[string]domain.ModuleAssetSpec{"amd64": {Name: "a.tar.gz"}},
	}))
	mods := f.Modules()
	if len(mods) != 1 {
		t.Fatalf("Modules len = %d", len(mods))
	}
	mods[0].Assets["amd64"] = domain.ModuleAssetSpec{Name: "mutated"}
	if f.Modules()[0].Assets["amd64"].Name != "a.tar.gz" {
		t.Fatal("Modules mutated in FSM")
	}

	apply(t, f, raftstore.PutSettings("core", map[string]string{"k": "v"}))
	gotSettings := f.Settings("core")
	gotSettings["k"] = "mutated"
	if f.Settings("core")["k"] != "v" || f.Settings("missing") != nil {
		t.Fatal("Settings mutated in FSM or missing non-nil")
	}

	apply(t, f, raftstore.InitServiceIDs(domain.ServiceIDs{UID: 109, GID: 112}))
	apply(t, f, raftstore.InitClusterID("a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1"))
	if f.ServiceIDs() != (domain.ServiceIDs{UID: 109, GID: 112}) || f.ClusterID() != "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1" {
		t.Fatal("ServiceIDs / ClusterID mismatch")
	}

	// 9. Tokens (ExpiresAt ptr, OwnerRoles, Bases)
	tokExp := now.Add(24 * time.Hour)
	apply(t, f, raftstore.PutToken(domain.APIToken{
		ID:         "t1",
		Name:       "tok",
		ExpiresAt:  &tokExp,
		OwnerRoles: []string{"dev"},
		Bases:      []string{"prod"},
	}))
	if !f.HasToken("t1") || f.HasToken("missing") {
		t.Fatal("HasToken mismatch")
	}
	toks := f.Tokens()
	if len(toks) != 1 {
		t.Fatalf("Tokens len = %d", len(toks))
	}
	*toks[0].ExpiresAt = time.Unix(1, 0)
	toks[0].OwnerRoles[0] = "mutated"
	toks[0].Bases[0] = "mutated"
	againToks := f.Tokens()
	if !againToks[0].ExpiresAt.Equal(tokExp) || againToks[0].OwnerRoles[0] != "dev" || againToks[0].Bases[0] != "prod" {
		t.Fatalf("Tokens mutated in FSM: %+v", againToks[0])
	}

	// 10. Users (Salt, Hash)
	apply(t, f, raftstore.PutUser(domain.User{ID: "u1", Salt: []byte{1, 2}, Hash: []byte{3, 4}}))
	gotUser, ok := f.User("u1")
	if !ok {
		t.Fatal("User(u1): expected true")
	}
	gotUser.Salt[0] = 99
	gotUser.Hash[0] = 99
	users := f.Users()
	if len(users) != 1 {
		t.Fatalf("Users len = %d", len(users))
	}
	users[0].Hash[1] = 88
	againUser, _ := f.User("u1")
	if againUser.Salt[0] != 1 || againUser.Hash[0] != 3 || againUser.Hash[1] != 4 {
		t.Fatalf("User mutated in FSM: %+v", againUser)
	}

	// 11. ModuleData
	apply(t, f, raftstore.PutModuleData("audit", "k1", []byte("val1")))
	md := f.ModuleData("audit")
	if string(md["k1"]) != "val1" {
		t.Fatalf("ModuleData = %v", md)
	}
	md["k1"][0] = 'X'
	md["k2"] = []byte("extra")
	againMD := f.ModuleData("audit")
	if string(againMD["k1"]) != "val1" || len(againMD) != 1 {
		t.Fatalf("ModuleData mutated in FSM: %v", againMD)
	}

	// 12. BaseRefresh (Source.Databases, LastRun)
	apply(t, f, raftstore.SetBaseRefresh(domain.BaseRefresh{
		Base:   name("prod"),
		Every:  time.Hour,
		Source: domain.RefreshSource{Host: "h", Databases: []string{"db1"}},
	}))
	apply(t, f, raftstore.RecordBaseRefreshRun(name("prod"), domain.RefreshRun{OK: true}))
	if !f.HasBaseRefresh("prod") || f.HasBaseRefresh("missing") {
		t.Fatal("HasBaseRefresh mismatch")
	}
	gotRef, ok := f.BaseRefresh("prod")
	if !ok {
		t.Fatal("BaseRefresh(prod): expected true")
	}
	gotRef.Source.Databases[0] = "mutated"
	gotRef.LastRun.OK = false
	refs := f.BaseRefreshes()
	if len(refs) != 1 {
		t.Fatalf("BaseRefreshes len = %d", len(refs))
	}
	refs[0].Source.Databases[0] = "mutated2"
	againRef, _ := f.BaseRefresh("prod")
	if againRef.Source.Databases[0] != "db1" || !againRef.LastRun.OK {
		t.Fatalf("BaseRefresh mutated in FSM: %+v", againRef)
	}

	// 13. UpdateCheck & Rollout
	apply(t, f, raftstore.PutUpdateCheck(domain.UpdateCheck{
		By:       "n1",
		Packages: map[string][]domain.PackageVersion{"db-branch": {{Version: "0.8.2"}}},
	}))
	gotUpd, ok := f.UpdateCheck()
	if !ok {
		t.Fatal("UpdateCheck: expected true")
	}
	gotUpd.Packages["db-branch"][0].Version = "mutated"
	againUpd, _ := f.UpdateCheck()
	if againUpd.Packages["db-branch"][0].Version != "0.8.2" {
		t.Fatalf("UpdateCheck mutated in FSM: %+v", againUpd)
	}

	r := domain.NewRollout("r1", "0.8.3", []string{"n1"}, map[string]string{"n1": "0.8.2"}, now)
	r.Notes = []string{"note1"}
	r.Modules = map[string]string{"audit": "0.1.0"}
	apply(t, f, raftstore.StartRollout(r))
	gotRoll, ok := f.Rollout()
	if !ok {
		t.Fatal("Rollout: expected true")
	}
	gotRoll.Notes[0] = "mutated"
	gotRoll.Order[0] = "mutated"
	gotRoll.Modules["audit"] = "mutated"
	gotRoll.Nodes["n1"] = domain.NodeUpdate{State: domain.NodeFailed}
	againRoll, _ := f.Rollout()
	if againRoll.Notes[0] != "note1" || againRoll.Order[0] != "n1" ||
		againRoll.Modules["audit"] != "0.1.0" || againRoll.Nodes["n1"].State != domain.NodePending {
		t.Fatalf("Rollout mutated in FSM: %+v", againRoll)
	}

	// 14. OAuthClient, OAuthCode, OAuthGrant
	apply(t, f, raftstore.PutOAuthClient(domain.OAuthClient{ID: "c1", RedirectURIs: []string{"http://localhost/cb"}}))
	apply(t, f, raftstore.PutOAuthCode(domain.OAuthCode{ID: "code1", OwnerRoles: []string{"dev"}}))
	apply(t, f, raftstore.PutOAuthGrant(domain.OAuthGrant{ID: "g1", OwnerRoles: []string{"dev"}}))
	if !f.HasOAuthClient("c1") || !f.HasOAuthCode("code1") || !f.HasOAuthGrant("g1") {
		t.Fatal("HasOAuth* mismatch")
	}
	oc, _ := f.OAuthClient("c1")
	oc.RedirectURIs[0] = "mutated"
	ocs := f.OAuthClients()
	ocs[0].RedirectURIs[0] = "mutated2"
	if againOC, _ := f.OAuthClient("c1"); againOC.RedirectURIs[0] != "http://localhost/cb" {
		t.Fatal("OAuthClient mutated in FSM")
	}

	ocode, _ := f.OAuthCode("code1")
	ocode.OwnerRoles[0] = "mutated"
	ocodes := f.OAuthCodes()
	ocodes[0].OwnerRoles[0] = "mutated2"
	if againCode, _ := f.OAuthCode("code1"); againCode.OwnerRoles[0] != "dev" {
		t.Fatal("OAuthCode mutated in FSM")
	}

	ogrant, _ := f.OAuthGrant("g1")
	ogrant.OwnerRoles[0] = "mutated"
	ogrants := f.OAuthGrants()
	ogrants[0].OwnerRoles[0] = "mutated2"
	if againGrant, _ := f.OAuthGrant("g1"); againGrant.OwnerRoles[0] != "dev" {
		t.Fatal("OAuthGrant mutated in FSM")
	}
}
