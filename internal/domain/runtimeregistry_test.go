package domain_test

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/db-branch/db-branch/internal/domain"
)

func TestRuntimeRegistry_登録された任意のエンジンをParseRuntimeRefで受理し未登録エンジンを拒否できる(t *testing.T) {
	reg := domain.NewRuntimeRegistry()
	if err := reg.Register(domain.EngineSpec{Engine: "clickhouse", DisplayName: "ClickHouse"}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	got, err := reg.Parse("clickhouse@25.3.1")
	if err != nil {
		t.Fatalf("Parse(clickhouse@25.3.1): %v", err)
	}
	if want := (domain.RuntimeRef{Engine: "clickhouse", Version: "25.3.1"}); got != want {
		t.Errorf("Parse = %+v, want %+v", got, want)
	}

	if _, err := reg.Parse("oracle@19.0"); !errors.Is(err, domain.ErrInvalidRuntime) {
		t.Errorf("Parse(oracle@19.0) error = %v, want ErrInvalidRuntime", err)
	}
}

func TestRuntimeRegistry_不正なEngineSpecの登録を拒否する(t *testing.T) {
	cases := map[string]domain.EngineSpec{
		"空の名前":       {},
		"大文字":        {Engine: "ClickHouse"},
		"数字始まり":      {Engine: "1db"},
		"長すぎる名前":     {Engine: domain.Engine("a" + strings.Repeat("b", 31))},
		"@を含む":       {Engine: "my@sql"},
		"rootで動かす":   {Engine: "evil", RunAsUser: "root"},
		"Primaryなし":  {Engine: "x", Protocols: []domain.ProtocolPort{{Name: "http"}}},
		"Primaryが2つ": {Engine: "x", Protocols: []domain.ProtocolPort{{Name: "a", Primary: true}, {Name: "b", Primary: true}}},
		"プロトコル名の重複":  {Engine: "x", Protocols: []domain.ProtocolPort{{Name: "a", Primary: true}, {Name: "a"}}},
		"プロトコル名が空":   {Engine: "x", Protocols: []domain.ProtocolPort{{Primary: true}}},
		"正規表現が壊れている": {Engine: "x", VersionPattern: "^($"},
		"負のメモリ固定分":   {Engine: "x", MemoryOverheadMB: -1},
		"大きすぎるメモリ固定分": {Engine: "x", MemoryOverheadMB: 1<<20 + 1},
	}
	for name, spec := range cases {
		reg := domain.NewRuntimeRegistry()
		if err := reg.Register(spec); !errors.Is(err, domain.ErrInvalidEngineSpec) {
			t.Errorf("%s: Register error = %v, want ErrInvalidEngineSpec", name, err)
		}
		if _, ok := reg.Spec(spec.Engine); ok {
			t.Errorf("%s: rejected spec was registered", name)
		}
	}
}

func TestRuntimeRegistry_同じエンジンの二重登録を拒否する(t *testing.T) {
	reg := domain.NewRuntimeRegistry()
	if err := reg.Register(domain.EngineSpec{Engine: "clickhouse"}); err != nil {
		t.Fatal(err)
	}
	err := reg.Register(domain.EngineSpec{Engine: "clickhouse", DisplayName: "other"})
	if !errors.Is(err, domain.ErrInvalidEngineSpec) {
		t.Errorf("duplicate Register error = %v, want ErrInvalidEngineSpec", err)
	}
	if s, _ := reg.Spec("clickhouse"); s.DisplayName != "" {
		t.Errorf("duplicate replaced the first spec: %+v", s)
	}
}

func TestDefaultRuntimes_MySQLとPostgreSQLが組み込みで登録されている(t *testing.T) {
	my, ok := domain.DefaultRuntimes.Spec(domain.MySQL)
	if !ok || my.DisplayName != "MySQL" || my.CollationBound {
		t.Errorf("mysql spec = %+v, %v", my, ok)
	}
	pg, ok := domain.DefaultRuntimes.Spec(domain.Postgres)
	if !ok || pg.DisplayName != "PostgreSQL" || !pg.CollationBound {
		t.Errorf("postgres spec = %+v, %v", pg, ok)
	}
	for _, s := range []domain.EngineSpec{my, pg} {
		if len(s.Protocols) != 1 || !s.Protocols[0].Primary {
			t.Errorf("%s protocols = %+v, want one primary port", s.Engine, s.Protocols)
		}
		if !s.Capabilities.Query || !s.Capabilities.Upgrade || !s.Capabilities.Checkpoints {
			t.Errorf("%s capabilities = %+v", s.Engine, s.Capabilities)
		}
	}
	if !my.Capabilities.HistoryRecord || pg.Capabilities.HistoryRecord {
		t.Errorf("history record: mysql %v postgres %v, want true/false (today only MySQL records)", my.Capabilities.HistoryRecord, pg.Capabilities.HistoryRecord)
	}
	if my.MemoryOverheadMB != domain.DefaultMySQLOverheadMB {
		t.Errorf("mysql MemoryOverheadMB = %d, want %d", my.MemoryOverheadMB, domain.DefaultMySQLOverheadMB)
	}
	if pg.MemoryOverheadMB != domain.DefaultPostgresOverheadMB {
		t.Errorf("postgres MemoryOverheadMB = %d, want %d", pg.MemoryOverheadMB, domain.DefaultPostgresOverheadMB)
	}
	mdb, ok := domain.DefaultRuntimes.Spec(domain.MariaDB)
	if !ok || mdb.MemoryOverheadMB != domain.DefaultMariaDBOverheadMB {
		t.Errorf("mariadb spec = %+v (%v), want MemoryOverheadMB=%d", mdb, ok, domain.DefaultMariaDBOverheadMB)
	}
}

func TestDefaultRuntimes_PostgreSQLはrecordsizeが8KでMySQLとMariaDBは16Kのまま(t *testing.T) {
	for _, tc := range []struct {
		engine domain.Engine
		want   string
	}{
		{domain.MySQL, "16K"},
		{domain.MariaDB, "16K"},
		{domain.Postgres, "8K"},
	} {
		spec, ok := domain.DefaultRuntimes.Spec(tc.engine)
		if !ok {
			t.Fatalf("%s not registered", tc.engine)
		}
		if got := spec.ZFSProps["recordsize"]; got != tc.want {
			t.Errorf("%s ZFSProps[recordsize] = %q, want %q", tc.engine, got, tc.want)
		}
		if got := spec.ZFSProps["compression"]; got != "lz4" {
			t.Errorf("%s ZFSProps[compression] = %q, want lz4", tc.engine, got)
		}
	}
}

func TestEngineOverheadMB_宣言があればそれを使い未宣言や未登録は256MBを使う(t *testing.T) {
	swapDefaultRuntimes(t)
	if err := domain.DefaultRuntimes.Register(domain.EngineSpec{Engine: "clickhouse", MemoryOverheadMB: 512}); err != nil {
		t.Fatal(err)
	}
	if err := domain.DefaultRuntimes.Register(domain.EngineSpec{Engine: "mongodb"}); err != nil {
		t.Fatal(err)
	}
	if got := domain.EngineOverheadMB("clickhouse"); got != 512 {
		t.Errorf("clickhouse = %d, want 512", got)
	}
	if got := domain.EngineOverheadMB("mongodb"); got != domain.DefaultServerOverheadMB {
		t.Errorf("mongodb = %d, want %d", got, domain.DefaultServerOverheadMB)
	}
	if got := domain.EngineOverheadMB("unknown"); got != domain.DefaultServerOverheadMB {
		t.Errorf("unknown = %d, want %d", got, domain.DefaultServerOverheadMB)
	}
}

func TestMySQLProfile_検証とプロファイル別既定固定分を返す(t *testing.T) {
	if domain.DefaultMySQLProfile != domain.MySQLProfileLight {
		t.Fatalf("DefaultMySQLProfile = %q, want %q", domain.DefaultMySQLProfile, domain.MySQLProfileLight)
	}
	for _, valid := range []string{domain.MySQLProfileLight, domain.MySQLProfileStandard} {
		if err := domain.ValidateMySQLProfile(valid); err != nil {
			t.Errorf("ValidateMySQLProfile(%q) = %v, want nil", valid, err)
		}
	}
	for _, invalid := range []string{"", "fast", "LIGHT", "heavy"} {
		if err := domain.ValidateMySQLProfile(invalid); err == nil {
			t.Errorf("ValidateMySQLProfile(%q) = nil, want error", invalid)
		}
	}
	if domain.DefaultMySQLStandardOverheadMB != 448 || domain.DefaultMariaDBStandardOverheadMB != 448 {
		t.Errorf("standard overheads = (%d, %d), want (448, 448)", domain.DefaultMySQLStandardOverheadMB, domain.DefaultMariaDBStandardOverheadMB)
	}
	cases := []struct {
		engine     domain.Engine
		profile    string
		perfSchema bool
		want       int
	}{
		{domain.MySQL, domain.MySQLProfileLight, false, domain.DefaultMySQLOverheadMB},
		{domain.MySQL, "", false, domain.DefaultMySQLOverheadMB},
		{domain.MySQL, domain.MySQLProfileLight, true, domain.DefaultMySQLOverheadMB + domain.DefaultMySQLPerfSchemaOverheadMB},
		{domain.MySQL, domain.MySQLProfileStandard, true, domain.DefaultMySQLStandardOverheadMB},
		{domain.MySQL, domain.MySQLProfileStandard, false, domain.DefaultMySQLStandardNoPSOverheadMB},
		{domain.MariaDB, domain.MySQLProfileLight, false, domain.DefaultMariaDBOverheadMB},
		{domain.MariaDB, "", false, domain.DefaultMariaDBOverheadMB},
		{domain.MariaDB, domain.MySQLProfileLight, true, domain.DefaultMariaDBOverheadMB + domain.DefaultMariaDBPerfSchemaOverheadMB},
		{domain.MariaDB, domain.MySQLProfileStandard, true, domain.DefaultMariaDBStandardOverheadMB},
		{domain.MariaDB, domain.MySQLProfileStandard, false, domain.DefaultMariaDBStandardNoPSOverheadMB},
		{domain.Postgres, domain.MySQLProfileStandard, true, domain.DefaultPostgresOverheadMB},
	}
	for _, tc := range cases {
		if got := domain.DefaultMySQLOverheadForProfile(tc.engine, tc.profile, tc.perfSchema); got != tc.want {
			t.Errorf("DefaultMySQLOverheadForProfile(%s, %q, %v) = %d, want %d", tc.engine, tc.profile, tc.perfSchema, got, tc.want)
		}
	}
}

func TestParseRuntimeRef_既定のレジストリに後から登録したエンジンも受理する(t *testing.T) {
	swapDefaultRuntimes(t)
	if err := domain.DefaultRuntimes.Register(domain.EngineSpec{Engine: "parsetest", VersionPattern: `^[0-9]{2}\.[0-9]+$`}); err != nil {
		t.Fatal(err)
	}
	if _, err := domain.ParseRuntimeRef("parsetest@25.3"); err != nil {
		t.Errorf("registered engine refused: %v", err)
	}
	if _, err := domain.ParseRuntimeRef("parsetest@25.3.1"); !errors.Is(err, domain.ErrInvalidRuntime) {
		t.Errorf("version outside the engine's pattern: error = %v, want ErrInvalidRuntime", err)
	}
	var r domain.RuntimeRef
	if err := r.UnmarshalText([]byte("parsetest@25.3")); err != nil || r.Engine != "parsetest" {
		t.Errorf("UnmarshalText = %+v, %v", r, err)
	}
}

func TestCollationBound_登録されたエンジンの宣言に従い未登録は偽(t *testing.T) {
	swapDefaultRuntimes(t)
	if err := domain.DefaultRuntimes.Register(domain.EngineSpec{Engine: "collbound", CollationBound: true}); err != nil {
		t.Fatal(err)
	}
	if !domain.CollationBound("collbound") || domain.CollationBound("unregistered") {
		t.Error("CollationBound must follow the registered spec")
	}
}

func TestBranchDSN_エンジンの宣言したFormatDSNに委譲する(t *testing.T) {
	swapDefaultRuntimes(t)
	err := domain.DefaultRuntimes.Register(domain.EngineSpec{Engine: "dsntest", FormatDSN: func(host string, port int, user, password string) string {
		return "dsntest://" + user + ":" + password + "@" + host + ":" + strconv.Itoa(port) + "/db1"
	}})
	if err != nil {
		t.Fatal(err)
	}
	b := domain.Branch{Runtime: domain.RuntimeRef{Engine: "dsntest", Version: "1.0"}, User: "u", Password: "p", Port: 9}
	if got := b.DSN("h"); got != "dsntest://u:p@h:9/db1" {
		t.Errorf("DSN = %q", got)
	}
}

func TestBranchDSN_FormatDSNのないエンジンは標準の形になる(t *testing.T) {
	swapDefaultRuntimes(t)
	if err := domain.DefaultRuntimes.Register(domain.EngineSpec{Engine: "plaindsn"}); err != nil {
		t.Fatal(err)
	}
	b := domain.Branch{Runtime: domain.RuntimeRef{Engine: "plaindsn", Version: "1.0"}, User: "u", Password: "p", Port: 9}
	if got := b.DSN("h"); got != "plaindsn://u:p@h:9/" {
		t.Errorf("DSN = %q", got)
	}
}

func TestCheckUpgradePath_エンジンの宣言した検証に委譲する(t *testing.T) {
	swapDefaultRuntimes(t)
	veto := errors.New("veto")
	err := domain.DefaultRuntimes.Register(domain.EngineSpec{Engine: "uptest", CheckUpgradePath: func(from, to domain.RuntimeRef) error { return veto }})
	if err != nil {
		t.Fatal(err)
	}
	from, to := domain.RuntimeRef{Engine: "uptest", Version: "1.0"}, domain.RuntimeRef{Engine: "uptest", Version: "1.1"}
	if got := domain.CheckUpgradePath(from, to); !errors.Is(got, veto) {
		t.Errorf("CheckUpgradePath = %v, want the engine's verdict", got)
	}
	// engine-independent rules still come first
	if got := domain.CheckUpgradePath(to, from); !errors.Is(got, domain.ErrUpgradeRefused) {
		t.Errorf("downgrade = %v, want ErrUpgradeRefused", got)
	}
}

func TestCheckUpgradePath_検証を宣言しないエンジンは新しい版への移行を許す(t *testing.T) {
	swapDefaultRuntimes(t)
	if err := domain.DefaultRuntimes.Register(domain.EngineSpec{Engine: "nocheck"}); err != nil {
		t.Fatal(err)
	}
	from, to := domain.RuntimeRef{Engine: "nocheck", Version: "1.0"}, domain.RuntimeRef{Engine: "nocheck", Version: "2.0"}
	if err := domain.CheckUpgradePath(from, to); err != nil {
		t.Errorf("CheckUpgradePath = %v", err)
	}
}

func TestEngineSpec_DSNは宣言したFormatDSNかなければ標準の形で組み立てる(t *testing.T) {
	plain := domain.EngineSpec{Engine: "x"}
	if got := plain.DSN("::1", 5, "u", "p"); got != "x://u:p@[::1]:5/" {
		t.Errorf("DSN = %q", got)
	}
	custom := domain.EngineSpec{Engine: "x", FormatDSN: func(host string, port int, user, password string) string { return "custom" }}
	if got := custom.DSN("h", 1, "u", "p"); got != "custom" {
		t.Errorf("DSN = %q", got)
	}
}

func TestRuntimeRegistry_CheckUpgradePathは自分のレジストリの宣言で判定する(t *testing.T) {
	reg := domain.NewRuntimeRegistry()
	veto := errors.New("veto")
	if err := reg.Register(domain.EngineSpec{Engine: "x", CheckUpgradePath: func(from, to domain.RuntimeRef) error { return veto }}); err != nil {
		t.Fatal(err)
	}
	from, to := domain.RuntimeRef{Engine: "x", Version: "1.0"}, domain.RuntimeRef{Engine: "x", Version: "1.1"}
	if err := reg.CheckUpgradePath(from, to); !errors.Is(err, veto) {
		t.Errorf("CheckUpgradePath = %v, want the engine's verdict", err)
	}
	// the same refs are unknown to the default registry, which has no verdict on them
	if err := domain.CheckUpgradePath(from, to); err != nil {
		t.Errorf("default registry = %v", err)
	}
}

// swapDefaultRuntimes gives the test its own copy of the built-in registry, so
// engines it registers do not outlive it (go test -count=2 stays green).
func swapDefaultRuntimes(t *testing.T) {
	t.Helper()
	old := domain.DefaultRuntimes
	domain.DefaultRuntimes = domain.NewBuiltinRuntimes()
	t.Cleanup(func() { domain.DefaultRuntimes = old })
}

func TestNewBuiltinRuntimes_毎回独立した標準エンジンだけのレジストリを返す(t *testing.T) {
	a, b := domain.NewBuiltinRuntimes(), domain.NewBuiltinRuntimes()
	if err := a.Register(domain.EngineSpec{Engine: "extra"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := b.Spec("extra"); ok {
		t.Error("registries share state")
	}
	if got := b.Engines(); len(got) != 3 || got[0] != domain.MariaDB || got[1] != domain.MySQL || got[2] != domain.Postgres {
		t.Errorf("Engines = %v", got)
	}
	spec, ok := b.Spec(domain.MariaDB)
	if !ok {
		t.Fatalf("missing MariaDB spec")
	}
	wantCaps := domain.RuntimeCaps{
		Query: true, Checkpoints: true, Upgrade: true, SourceDump: true, UpdateStats: true,
	}
	if spec.DisplayName != "MariaDB" || spec.Capabilities != wantCaps {
		t.Errorf("MariaDB spec = %+v", spec)
	}
}

func TestRuntimeRegistry_VersionPatternは前後を固定した式だけを受理する(t *testing.T) {
	for _, pat := range []string{`[0-9]+`, `^[0-9]+`, `[0-9]+$`} {
		reg := domain.NewRuntimeRegistry()
		if err := reg.Register(domain.EngineSpec{Engine: "x", VersionPattern: pat}); !errors.Is(err, domain.ErrInvalidEngineSpec) {
			t.Errorf("pattern %q: Register = %v, want ErrInvalidEngineSpec", pat, err)
		}
	}
	reg := domain.NewRuntimeRegistry()
	if err := reg.Register(domain.EngineSpec{Engine: "x", VersionPattern: `^[0-9]+$`}); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Parse("x@1/../../y"); !errors.Is(err, domain.ErrInvalidRuntime) {
		t.Errorf("Parse with a path in the version = %v", err)
	}
}

func TestRuntimeRegistry_登録したSpecは呼び出し側の変更から守られる(t *testing.T) {
	props := map[string]string{"recordsize": "128K"}
	ports := []domain.ProtocolPort{{Name: "http", Primary: true}}
	reg := domain.NewRuntimeRegistry()
	if err := reg.Register(domain.EngineSpec{Engine: "x", ZFSProps: props, Protocols: ports}); err != nil {
		t.Fatal(err)
	}
	props["recordsize"], ports[0].Name = "8K", "evil" // the registrant changes its own values later
	got, _ := reg.Spec("x")
	got.ZFSProps["recordsize"], got.Protocols[0].Name = "4K", "worse" // so does a reader
	again, _ := reg.Spec("x")
	if again.ZFSProps["recordsize"] != "128K" || again.Protocols[0].Name != "http" {
		t.Errorf("the registered spec changed: %+v", again)
	}
}

func TestRuntimeRegistry_VersionPatternの選択肢やパス区切りを許す式を拒否する(t *testing.T) {
	for _, pat := range []string{`^[0-9]+\.[0-9]+|x$`, `^.+$`, `^[0-9./]+$`, `^\S+$`, `^(1|[^ ]+)$`, `^[0-9]*\.?[0-9]*$`, `^[^/\\ \n.]+$`, `^[0-9a-z%$;-]+$`, `^[a-z/]+$`, `^[a-z ]+$`, `^[a-z%]+$`, `^[a-z;]+$`, `^[a-z\t]+$`, `^[a-z\\]+$`} {
		reg := domain.NewRuntimeRegistry()
		if err := reg.Register(domain.EngineSpec{Engine: "x", VersionPattern: pat}); !errors.Is(err, domain.ErrInvalidEngineSpec) {
			t.Errorf("pattern %q: Register = %v, want ErrInvalidEngineSpec", pat, err)
		}
	}
	// an alternation inside the anchors is still fine
	reg := domain.NewRuntimeRegistry()
	if err := reg.Register(domain.EngineSpec{Engine: "x", VersionPattern: `^(25|26)\.[0-9]+$`}); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Parse("x@25.3"); err != nil {
		t.Errorf("Parse = %v", err)
	}
	if _, err := reg.Parse("x@27.3"); !errors.Is(err, domain.ErrInvalidRuntime) {
		t.Errorf("Parse(27.3) = %v", err)
	}
}

func TestEngineSpec_Cloneは元と独立した複製を返す(t *testing.T) {
	a := domain.EngineSpec{Engine: "x", ZFSProps: map[string]string{"k": "v"}, Protocols: []domain.ProtocolPort{{Name: "p", Primary: true}}}
	b := a.Clone()
	b.ZFSProps["k"], b.Protocols[0].Name = "w", "q"
	if a.ZFSProps["k"] != "v" || a.Protocols[0].Name != "p" {
		t.Errorf("Clone shares state: %+v", a)
	}
}

func TestRuntimeRegistry_CheckUpgradePath_数字で始まらない版は文字列として順序づける(t *testing.T) {
	reg := domain.NewRuntimeRegistry()
	if err := reg.Register(domain.EngineSpec{Engine: "rolling", VersionPattern: `^[a-z]+[0-9]+$`}); err != nil {
		t.Fatal(err)
	}
	ref := func(v string) domain.RuntimeRef { return domain.RuntimeRef{Engine: "rolling", Version: v} }
	cases := []struct {
		from, to string
		want     string // "" = allowed
	}{
		{"v1", "v2", ""},
		{"v2", "v10", ""}, // 10 is after 2, not before "2" as text
		{"v10", "v2", "downgrade"},
		{"v2", "v1", "downgrade"},
		{"v2", "v2", "already runs"},
		{"alpha1", "beta1", ""},
	}
	for _, c := range cases {
		err := reg.CheckUpgradePath(ref(c.from), ref(c.to))
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s -> %s: %v", c.from, c.to, err)
		case c.want != "" && (!errors.Is(err, domain.ErrUpgradeRefused) || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s -> %s: err = %v, want %q", c.from, c.to, err, c.want)
		}
	}
}

func TestRuntimeRegistry_CheckUpgradePath_段数が多い版や末尾が英字の版も順序づける(t *testing.T) {
	reg := domain.NewRuntimeRegistry()
	if err := reg.Register(domain.EngineSpec{Engine: "ch", VersionPattern: `^v?[0-9]+(\.[0-9]+)*[a-z]*$`}); err != nil {
		t.Fatal(err)
	}
	ref := func(v string) domain.RuntimeRef { return domain.RuntimeRef{Engine: "ch", Version: v} }
	cases := []struct {
		from, to string
		want     string // "" = allowed
	}{
		{"25.3.1.2703", "25.3.2.100", ""},
		{"25.3.2.100", "25.3.1.2703", "downgrade"},
		{"25.3.1", "25.3.2.100", ""},
		{"25.3.2.100", "25.3.1", "downgrade"},
		{"25.3.1.2703", "25.3.1.2703", "already runs"},
		{"25.3.1.9", "25.3.1.10", ""},
		{"2026a", "2027a", ""},
		{"2027a", "2026a", "downgrade"},
		{"v1", "v1a", ""},
		{"v1a", "v1", "downgrade"},
		{"v1a", "v1b", ""},
		{"v1b", "v1a", "downgrade"},
		{"v007", "v7", "already runs"},
	}
	for _, c := range cases {
		err := reg.CheckUpgradePath(ref(c.from), ref(c.to))
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s -> %s: %v", c.from, c.to, err)
		case c.want != "" && (!errors.Is(err, domain.ErrUpgradeRefused) || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s -> %s: err = %v, want %q", c.from, c.to, err, c.want)
		}
	}
}

func TestCheckUpgradePath_組み込みエンジンの版の接尾辞は従来どおり数に含めない(t *testing.T) {
	err := domain.CheckUpgradePath(rt("mysql@8.4.13"), rt("mysql@8.4.13-custom"))
	if !errors.Is(err, domain.ErrUpgradeRefused) || !strings.Contains(err.Error(), "already runs") {
		t.Errorf("err = %v", err)
	}
}

func TestRuntimeRegistry_ZFSPropsにコアが管理するプロパティは指定できない(t *testing.T) {
	for _, key := range []string{"canmount", "mountpoint", "db-branch:line", "com.example:x", "readonly", "origin"} {
		reg := domain.NewRuntimeRegistry()
		err := reg.Register(domain.EngineSpec{Engine: "x", ZFSProps: map[string]string{key: "on"}})
		if !errors.Is(err, domain.ErrInvalidEngineSpec) {
			t.Errorf("ZFSProps[%q]: Register = %v, want ErrInvalidEngineSpec", key, err)
		}
	}
	reg := domain.NewRuntimeRegistry()
	if err := reg.Register(domain.EngineSpec{Engine: "x", ZFSProps: map[string]string{"recordsize": "128K", "compression": "lz4", "atime": "off"}}); err != nil {
		t.Errorf("ordinary dataset properties = %v", err)
	}
}

func TestRuntimeRegistry_CheckUpgradePath_桁が非常に多い数でも正しく順序づける(t *testing.T) {
	reg := domain.NewRuntimeRegistry()
	if err := reg.Register(domain.EngineSpec{Engine: "big", VersionPattern: `^[0-9]+(\.[0-9]+)*$`}); err != nil {
		t.Fatal(err)
	}
	ref := func(v string) domain.RuntimeRef { return domain.RuntimeRef{Engine: "big", Version: v} }
	if err := reg.CheckUpgradePath(ref("99999999999999999999.0.1"), ref("99999999999999999999.0.2")); err != nil {
		t.Errorf("upgrade between huge numbers = %v", err)
	}
	if err := reg.CheckUpgradePath(ref("99999999999999999999.0.2"), ref("99999999999999999999.0.1")); !errors.Is(err, domain.ErrUpgradeRefused) {
		t.Errorf("downgrade between huge numbers = %v", err)
	}
	if err := reg.CheckUpgradePath(ref("99999999999999999999.0.2"), ref("100000000000000000000.0.1")); err != nil {
		t.Errorf("upgrade across a digit-count boundary = %v", err)
	}
}

func TestRuntimeRegistry_ZFSPropsは性能調整用の許可リストと安全な値だけを受け付ける(t *testing.T) {
	bad := []map[string]string{
		{"sharenfs": "on"}, {"sharesmb": "on"}, {"setuid": "on"}, {"devices": "on"}, {"exec": "on"},
		{"zoned": "on"}, {"overlay": "on"}, {"encryption": "on"}, {"": "x"}, {"RecordSize": "128K"},
		{"recordsize": ""}, {"recordsize": "128K\nmountpoint=/"}, {"recordsize": "a b"}, {"recordsize": "-o x"},
	}
	for _, props := range bad {
		reg := domain.NewRuntimeRegistry()
		if err := reg.Register(domain.EngineSpec{Engine: "x", ZFSProps: props}); !errors.Is(err, domain.ErrInvalidEngineSpec) {
			t.Errorf("ZFSProps %q: Register = %v, want ErrInvalidEngineSpec", props, err)
		}
	}
	good := map[string]string{"recordsize": "128K", "compression": "zstd-3", "atime": "off", "xattr": "sa", "logbias": "throughput",
		"sync": "standard", "primarycache": "metadata", "redundant_metadata": "most"}
	if err := domain.NewRuntimeRegistry().Register(domain.EngineSpec{Engine: "x", ZFSProps: good}); err != nil {
		t.Errorf("performance tuning properties = %v", err)
	}
}
