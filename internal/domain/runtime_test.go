package domain_test

import (
	"errors"
	"testing"

	"github.com/db-branch/db-branch/internal/domain"
)

func TestParseRuntimeRef_エンジンとバージョンを読み取る(t *testing.T) {
	cases := map[string]domain.RuntimeRef{
		"mysql@8.4.13":        {Engine: domain.MySQL, Version: "8.4.13"},
		"mysql@8.4.13.1":      {Engine: domain.MySQL, Version: "8.4.13.1"},
		"mysql@26.10.0":       {Engine: domain.MySQL, Version: "26.10.0"},
		"mariadb@10.11.20":    {Engine: domain.MariaDB, Version: "10.11.20"},
		"mariadb@11.4.14":     {Engine: domain.MariaDB, Version: "11.4.14"},
		"postgres@17.2":       {Engine: domain.Postgres, Version: "17.2"},
		"mysql@8.4.13-custom": {Engine: domain.MySQL, Version: "8.4.13-custom"},
	}
	for s, want := range cases {
		got, err := domain.ParseRuntimeRef(s)
		if err != nil {
			t.Errorf("ParseRuntimeRef(%q) error: %v", s, err)
			continue
		}
		if got != want {
			t.Errorf("ParseRuntimeRef(%q) = %+v, want %+v", s, got, want)
		}
		if got.String() != s {
			t.Errorf("String() = %q, want %q", got.String(), s)
		}
	}
}

func TestParseRuntimeRef_不正な指定を拒否する(t *testing.T) {
	for _, s := range []string{
		"", "mysql", "mysql@", "@8.4", "oracle@19.0", "mysql@8", "mysql@latest",
		"mysql@8.4.13/../x", "mysql@8.4 .1", "MySQL@8.4.13", "mysql@8.4.13-",
	} {
		if _, err := domain.ParseRuntimeRef(s); !errors.Is(err, domain.ErrInvalidRuntime) {
			t.Errorf("ParseRuntimeRef(%q) error = %v, want ErrInvalidRuntime", s, err)
		}
	}
}

func TestPlatform_アーキテクチャとディストリビューションを組み立てて分ける(t *testing.T) {
	if got := domain.Platform("amd64", ""); got != "amd64" {
		t.Errorf("Platform without distro = %q", got)
	}
	p := domain.Platform("arm64", "ubuntu-26.04")
	arch, distro := domain.SplitPlatform(p)
	if p != "arm64/ubuntu-26.04" || arch != "arm64" || distro != "ubuntu-26.04" {
		t.Errorf("Platform = %q, split = %q %q", p, arch, distro)
	}
	if a, d := domain.SplitPlatform("amd64"); a != "amd64" || d != "" {
		t.Errorf("split of arch alone = %q %q", a, d)
	}
}

func TestPeerPlatform_ディストリビューションのない古いノードはUbuntu2404とみなす(t *testing.T) {
	if got := domain.PeerPlatform("amd64"); got != "amd64/ubuntu-24.04" {
		t.Errorf("legacy = %q", got)
	}
	if got := domain.PeerPlatform("amd64/ubuntu-26.04"); got != "amd64/ubuntu-26.04" {
		t.Errorf("explicit = %q", got)
	}
}

func TestProtocolRuntimeArtifacts_プロトコル33が予約されている(t *testing.T) {
	if domain.ProtocolRuntimeArtifacts != 33 {
		t.Fatalf("ProtocolRuntimeArtifacts = %d, want 33", domain.ProtocolRuntimeArtifacts)
	}
}

func TestProtocolMariaDB_プロトコル36が予約されている(t *testing.T) {
	if domain.ProtocolMariaDB != 36 {
		t.Fatalf("ProtocolMariaDB = %d, want 36", domain.ProtocolMariaDB)
	}
}

func TestRuntimeRef_UnmarshalTextは未登録エンジンでも構文が正しければデコードでき不正構文は拒否する(t *testing.T) {
	var ref domain.RuntimeRef
	if err := ref.UnmarshalText([]byte("unloadedengine@25.3.1")); err != nil {
		t.Fatalf("UnmarshalText(unloadedengine@25.3.1) = %v, want nil", err)
	}
	if ref.Engine != "unloadedengine" || ref.Version != "25.3.1" {
		t.Fatalf("decoded = %+v", ref)
	}
	for _, bad := range []string{"bad", "Bad@1.0", "unloaded@latest", "unloaded@1.0/../x"} {
		if err := ref.UnmarshalText([]byte(bad)); !errors.Is(err, domain.ErrInvalidRuntime) {
			t.Errorf("UnmarshalText(%q) = %v, want ErrInvalidRuntime", bad, err)
		}
	}
}

func TestEngineDefaultsAndHelpers_ループバックとエンジン判定と既定DBを返す(t *testing.T) {
	if domain.LoopbackHost != "127.0.0.1" {
		t.Fatalf("LoopbackHost = %q, want 127.0.0.1", domain.LoopbackHost)
	}
	if domain.DefaultPostgresDB != "postgres" {
		t.Fatalf("DefaultPostgresDB = %q, want postgres", domain.DefaultPostgresDB)
	}
	if !domain.MySQL.IsMySQLLike() || !domain.MariaDB.IsMySQLLike() || domain.Postgres.IsMySQLLike() || domain.Engine("mongodb").IsMySQLLike() {
		t.Fatalf("IsMySQLLike mismatch: mysql=%v mariadb=%v postgres=%v", domain.MySQL.IsMySQLLike(), domain.MariaDB.IsMySQLLike(), domain.Postgres.IsMySQLLike())
	}
	if got := domain.DefaultDBForEngine(domain.Postgres); got != "postgres" {
		t.Fatalf("DefaultDBForEngine(postgres) = %q, want postgres", got)
	}
	if got := domain.DefaultDBForEngine(domain.MySQL); got != "" {
		t.Fatalf("DefaultDBForEngine(mysql) = %q, want empty", got)
	}
	if got := domain.DefaultDBForEngine(domain.MariaDB); got != "" {
		t.Fatalf("DefaultDBForEngine(mariadb) = %q, want empty", got)
	}
}
