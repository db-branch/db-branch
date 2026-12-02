package domain_test

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/db-branch/db-branch/internal/domain"
)

func TestModuleSpec_従来のモジュールの保存形式は変わらず_新しい項目は空のとき書かない(t *testing.T) {
	b, _ := json.Marshal(domain.ModuleSpec{Name: "auth", Version: "1.0", Wanted: true})
	if string(b) != `{"name":"auth","version":"1.0","wanted":true}` {
		t.Errorf("a plain module is stored as %s", b)
	}
	var old domain.ModuleSpec
	if err := json.Unmarshal([]byte(`{"name":"auth","version":"1.0","wanted":true}`), &old); err != nil || old.IsRuntime() || old.Kind != "" || old.Source != "" {
		t.Errorf("state written before runtime modules = %+v, %v", old, err)
	}
	rt := domain.ModuleSpec{Name: "rt-clickhouse", Version: "0.1.0", Wanted: true, Kind: domain.ModuleKindRuntime, Source: domain.SourceLocal}
	b, _ = json.Marshal(rt)
	if string(b) != `{"name":"rt-clickhouse","version":"0.1.0","wanted":true,"kind":"runtime","source":"local"}` {
		t.Errorf("a runtime module is stored as %s", b)
	}
	var back domain.ModuleSpec
	if err := json.Unmarshal(b, &back); err != nil || !reflect.DeepEqual(back, rt) || !back.IsRuntime() || back.Engine() != "clickhouse" {
		t.Errorf("round trip = %+v, %v", back, err)
	}
}

func TestModuleSpec_ランタイムモジュールのパッケージは_db_branch_rt_エンジン名(t *testing.T) {
	if got := (domain.ModuleSpec{Name: "auth"}).Package(); got != "db-branch-auth" {
		t.Errorf("module package = %q", got)
	}
	rt := domain.ModuleSpec{Name: domain.RuntimeModuleName("clickhouse"), Kind: domain.ModuleKindRuntime}
	if rt.Name != "rt-clickhouse" || rt.Package() != "db-branch-rt-clickhouse" || rt.Engine() != "clickhouse" {
		t.Errorf("runtime module = %+v, package %q, engine %q", rt, rt.Package(), rt.Engine())
	}
	if (domain.ModuleSpec{Name: "auth"}).Engine() != "" {
		t.Error("a plain module has no engine")
	}
}

func TestValidModuleName_rt_で始まる名前はランタイムモジュール用に予約する(t *testing.T) {
	for _, n := range []string{"rt-clickhouse", "rt-", "rt-x"} {
		if err := domain.ValidModuleName(n); !errors.Is(err, domain.ErrInvalidModule) {
			t.Errorf("ValidModuleName(%q) = %v, want ErrInvalidModule", n, err)
		}
	}
	for _, n := range []string{"auth", "rtx", "art-x", "proxysql"} {
		if err := domain.ValidModuleName(n); err != nil {
			t.Errorf("ValidModuleName(%q) = %v", n, err)
		}
	}
}

func TestValidRuntimeModuleEngine_組み込み_長すぎる_不正な名前を拒否する(t *testing.T) {
	for _, e := range []string{"mysql", "postgres", "Click House", "", "a/b", "abcdefghijklmnopqrstu", "1db"} {
		if err := domain.ValidRuntimeModuleEngine(e); !errors.Is(err, domain.ErrInvalidModule) {
			t.Errorf("ValidRuntimeModuleEngine(%q) = %v, want ErrInvalidModule", e, err)
		}
	}
	for _, e := range []string{"clickhouse", "duckdb", "abcdefghijklmnopqrs"} {
		if err := domain.ValidRuntimeModuleEngine(e); err != nil {
			t.Errorf("ValidRuntimeModuleEngine(%q) = %v", e, err)
		}
	}
}

func TestPendingModules_ランタイムモジュールはプラグインの一覧と突き合わせない(t *testing.T) {
	specs := []domain.ModuleSpec{
		{Name: "auth", Version: "1", Wanted: true},
		{Name: "rt-clickhouse", Version: "1", Wanted: true, Kind: domain.ModuleKindRuntime},
	}
	// the plugin list never holds an engine: a runtime module must not lock the API out
	if got := domain.PendingModules(specs, []string{"auth"}); len(got) != 0 {
		t.Errorf("PendingModules = %v", got)
	}
	if got := domain.PendingModules(specs, nil); len(got) != 1 || got[0] != "auth" {
		t.Errorf("PendingModules = %v", got)
	}
}

func TestPendingRuntimeModules_読み込まれていない希望のエンジンを返す(t *testing.T) {
	specs := []domain.ModuleSpec{
		{Name: "auth", Version: "1", Wanted: true},
		{Name: "rt-clickhouse", Version: "1", Wanted: true, Kind: domain.ModuleKindRuntime},
		{Name: "rt-duckdb", Version: "1", Wanted: true, Kind: domain.ModuleKindRuntime, Source: domain.SourceLocal},
		{Name: "rt-gone", Version: "1", Wanted: false, Kind: domain.ModuleKindRuntime},
	}
	got := domain.PendingRuntimeModules(specs, []string{"clickhouse"})
	if len(got) != 1 || got[0] != "duckdb" {
		t.Errorf("PendingRuntimeModules = %v, want [duckdb] (a local one is waited for too)", got)
	}
	if got := domain.PendingRuntimeModules(specs, nil); len(got) != 2 {
		t.Errorf("PendingRuntimeModules = %v", got)
	}
}

func TestProtocolRuntimeModules_設計書が予約した21(t *testing.T) {
	if domain.ProtocolRuntimeModules != 21 {
		t.Errorf("ProtocolRuntimeModules = %d", domain.ProtocolRuntimeModules)
	}
}

func TestProtocolRuntimeModuleCluster_プロトコル35が予約されている(t *testing.T) {
	if domain.ProtocolRuntimeModuleCluster != 35 {
		t.Fatalf("ProtocolRuntimeModuleCluster = %d, want 35", domain.ProtocolRuntimeModuleCluster)
	}
	if domain.ProtocolRuntimeExtensions != 34 {
		t.Fatalf("ProtocolRuntimeExtensions = %d, want 34", domain.ProtocolRuntimeExtensions)
	}
}

func TestIsBuiltinEngine_組み込みエンジンだけ真を返す(t *testing.T) {
	if !domain.IsBuiltinEngine(domain.MySQL) || !domain.IsBuiltinEngine(domain.MariaDB) || !domain.IsBuiltinEngine(domain.Postgres) {
		t.Error("mysql, mariadb, and postgres must be built-in")
	}
	if err := domain.ValidRuntimeModuleEngine(string(domain.MariaDB)); err == nil {
		t.Error("ValidRuntimeModuleEngine(mariadb) must fail")
	}
	if domain.IsBuiltinEngine("clickhouse") || domain.IsBuiltinEngine("") {
		t.Error("external or empty engine must not be built-in")
	}
}

func TestModuleSpec_GitHub同期のランタイムモジュールは資産と鍵情報を保持してクローンできる(t *testing.T) {
	m := domain.ModuleSpec{
		Name:           domain.RuntimeModuleName("clickhouse"),
		Version:        "0.2.0",
		Wanted:         true,
		Kind:           domain.ModuleKindRuntime,
		Source:         domain.SourceGitHub,
		Repo:           "github.com/db-branch/db-branch-rt-clickhouse",
		Tag:            "v0.2.0",
		KeyID:          "dbbranch-rt-2026",
		KeyFingerprint: "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		PublicKey:      "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
		Assets: map[string]domain.ModuleAssetSpec{
			"amd64": {
				Name:   "db-branch-rt-clickhouse_0.2.0_linux_amd64.tar.gz",
				URL:    "https://github.com/db-branch/db-branch-rt-clickhouse/releases/download/v0.2.0/db-branch-rt-clickhouse_0.2.0_linux_amd64.tar.gz",
				SHA256: "63109ac967475258b7c3c5303dcf81d54129cf494b5ab9d6ed8535fc5ab529ff",
				Size:   5565321,
			},
		},
	}
	if !m.IsClusterSyncedRuntime() {
		t.Fatal("IsClusterSyncedRuntime() = false, want true")
	}
	if (domain.ModuleSpec{Name: "rt-clickhouse", Kind: domain.ModuleKindRuntime, Source: domain.SourceLocal}).IsClusterSyncedRuntime() {
		t.Fatal("SourceLocal must not be cluster synced")
	}
	cloned := m.Clone()
	cloned.Assets["amd64"] = domain.ModuleAssetSpec{Name: "mutated"}
	if m.Assets["amd64"].Name != "db-branch-rt-clickhouse_0.2.0_linux_amd64.tar.gz" {
		t.Fatal("Clone() shares Assets map")
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var back domain.ModuleSpec
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if back.Repo != m.Repo || back.Tag != m.Tag || back.KeyID != m.KeyID || back.Assets["amd64"].SHA256 != m.Assets["amd64"].SHA256 {
		t.Fatalf("round-trip mismatch: %+v", back)
	}
}

func TestPendingRuntimeModulesVersioned_未ロードだけでなく版違いもpendingとして返す(t *testing.T) {
	specs := []domain.ModuleSpec{
		{Name: "auth", Version: "1.0", Wanted: true},
		{Name: "rt-clickhouse", Version: "0.2.0", Wanted: true, Kind: domain.ModuleKindRuntime, Source: domain.SourceGitHub},
		{Name: "rt-duckdb", Version: "0.1.0", Wanted: true, Kind: domain.ModuleKindRuntime, Source: domain.SourceLocal},
		{Name: "rt-mongo", Version: "0.1.0", Wanted: true, Kind: domain.ModuleKindRuntime, Source: domain.SourceGitHub},
		{Name: "rt-gone", Version: "0.1.0", Wanted: false, Kind: domain.ModuleKindRuntime, Source: domain.SourceGitHub},
	}
	loaded := map[string]string{
		"clickhouse": "0.1.0", // stale version -> pending
		"duckdb":     "0.1.0", // up to date
	}
	got := domain.PendingRuntimeModulesVersioned(specs, loaded)
	if len(got) != 2 || got[0] != "clickhouse" || got[1] != "mongo" {
		t.Fatalf("PendingRuntimeModulesVersioned = %v, want [clickhouse mongo]", got)
	}

	// Ahead version of SourceGitHub and differing version of SourceAPT/Local must not wedge pending.
	specsAhead := []domain.ModuleSpec{
		{Name: "rt-clickhouse", Version: "0.2.0", Wanted: true, Kind: domain.ModuleKindRuntime, Source: domain.SourceGitHub},
		{Name: "rt-duckdb", Version: "0.1.0", Wanted: true, Kind: domain.ModuleKindRuntime, Source: domain.SourceAPT},
	}
	loadedAhead := map[string]string{
		"clickhouse": "0.3.0",
		"duckdb":     "0.1.0+apt1",
	}
	if p := domain.PendingRuntimeModulesVersioned(specsAhead, loadedAhead); len(p) != 0 {
		t.Fatalf("PendingRuntimeModulesVersioned (ahead / apt) = %v, want empty", p)
	}
}

func TestRuntimeModuleArtifact_EngineでRuntimeRefを組み立てる(t *testing.T) {
	m := domain.ModuleSpec{
		Name: "rt-clickhouse", Version: "0.2.0", Wanted: true, Kind: domain.ModuleKindRuntime, Source: domain.SourceGitHub,
		Assets: map[string]domain.ModuleAssetSpec{
			"amd64": {Name: "ch.tar.gz", URL: "https://example.invalid/ch.tar.gz", SHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Size: 42},
		},
	}
	art, ok := domain.RuntimeModuleArtifact(m, "amd64")
	if !ok || art.Ref.Engine != "clickhouse" || art.Ref.Version != "0.2.0" || art.Arch != "amd64" || art.Size != 42 {
		t.Fatalf("RuntimeModuleArtifact = %+v, ok=%v", art, ok)
	}
	if _, ok := domain.RuntimeModuleArtifact(m, "arm64"); ok {
		t.Fatal("missing arch should return ok=false")
	}
}
