package domain_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/db-branch/db-branch/internal/domain"
)

func TestSampleSQL_MySQLとPostgreSQLの合成データSQLを返し未知エンジンは拒否する(t *testing.T) {
	if domain.SampleBaseName != "shop" {
		t.Fatalf("SampleBaseName = %q, want shop", domain.SampleBaseName)
	}

	mySQL, ok := domain.SampleSQL(domain.MySQL)
	if !ok || mySQL == "" {
		t.Fatalf("SampleSQL(mysql) = (%q, %v), want non-empty true", mySQL, ok)
	}
	for _, want := range []string{"CREATE DATABASE IF NOT EXISTS shop", "USE shop", "customers", "products", "orders", "order_items", "WITH RECURSIVE"} {
		if !strings.Contains(mySQL, want) {
			t.Errorf("mysql sample SQL missing %q", want)
		}
	}

	pgSQL, ok := domain.SampleSQL(domain.Postgres)
	if !ok || pgSQL == "" {
		t.Fatalf("SampleSQL(postgres) = (%q, %v), want non-empty true", pgSQL, ok)
	}
	for _, want := range []string{"CREATE TABLE", "customers", "products", "orders", "order_items", "generate_series"} {
		if !strings.Contains(pgSQL, want) {
			t.Errorf("postgres sample SQL missing %q", want)
		}
	}

	mariaSQL, ok := domain.SampleSQL(domain.MariaDB)
	if !ok || mariaSQL == "" {
		t.Fatalf("SampleSQL(mariadb) = (%q, %v), want non-empty true", mariaSQL, ok)
	}
	for _, want := range []string{"CREATE DATABASE IF NOT EXISTS shop", "USE shop", "max_recursive_iterations", "customers", "products", "orders", "order_items", "WITH RECURSIVE"} {
		if !strings.Contains(mariaSQL, want) {
			t.Errorf("mariadb sample SQL missing %q", want)
		}
	}
	if strings.Contains(mariaSQL, "cte_max_recursion_depth") {
		t.Errorf("mariadb sample SQL must not use cte_max_recursion_depth")
	}

	if _, ok := domain.SampleSQL(domain.Engine("oracle")); ok {
		t.Errorf("SampleSQL(oracle) unexpectedly succeeded")
	}
}

func TestSampleRuntimeSuitable_MySQL5系を除外し8系以上とMariaDBとPostgreSQLを許可する(t *testing.T) {
	cases := []struct {
		ref  domain.RuntimeRef
		want bool
	}{
		{domain.RuntimeRef{Engine: domain.MySQL, Version: "8.4.13"}, true},
		{domain.RuntimeRef{Engine: domain.MySQL, Version: "8.0.46"}, true},
		{domain.RuntimeRef{Engine: domain.MySQL, Version: "9.6.0"}, true},
		{domain.RuntimeRef{Engine: domain.MySQL, Version: "5.7.44"}, false},
		{domain.RuntimeRef{Engine: domain.MySQL, Version: "5.6.51"}, false},
		{domain.RuntimeRef{Engine: domain.MariaDB, Version: "10.11.20"}, true},
		{domain.RuntimeRef{Engine: domain.MariaDB, Version: "11.4.14"}, true},
		{domain.RuntimeRef{Engine: domain.MariaDB, Version: "12.3.4"}, true},
		{domain.RuntimeRef{Engine: domain.Postgres, Version: "19.0"}, true},
		{domain.RuntimeRef{Engine: domain.Postgres, Version: "17.12"}, true},
		{domain.RuntimeRef{Engine: domain.Engine("clickhouse"), Version: "25.3.1"}, false},
	}
	for _, tc := range cases {
		if got := domain.SampleRuntimeSuitable(tc.ref); got != tc.want {
			t.Errorf("SampleRuntimeSuitable(%s) = %v, want %v", tc.ref, got, tc.want)
		}
	}
}

func TestSampleDefaultSeriesとRuntimeSeries_MySQL80系とMariaDB114系とPostgreSQL18系を返す(t *testing.T) {
	if s, ok := domain.SampleDefaultSeries(domain.MySQL); !ok || s != "8.0" {
		t.Errorf("SampleDefaultSeries(mysql) = (%q, %v), want (8.0, true)", s, ok)
	}
	if s, ok := domain.SampleDefaultSeries(domain.MariaDB); !ok || s != "11.4" {
		t.Errorf("SampleDefaultSeries(mariadb) = (%q, %v), want (11.4, true)", s, ok)
	}
	if s, ok := domain.SampleDefaultSeries(domain.Postgres); !ok || s != "18" {
		t.Errorf("SampleDefaultSeries(postgres) = (%q, %v), want (18, true)", s, ok)
	}
	if _, ok := domain.SampleDefaultSeries(domain.Engine("oracle")); ok {
		t.Errorf("SampleDefaultSeries(oracle) unexpectedly succeeded")
	}

	cases := []struct {
		ref  domain.RuntimeRef
		want string
	}{
		{domain.RuntimeRef{Engine: domain.MySQL, Version: "8.0.46"}, "8.0"},
		{domain.RuntimeRef{Engine: domain.MySQL, Version: "8.4.13-custom"}, "8.4"},
		{domain.RuntimeRef{Engine: domain.MariaDB, Version: "11.4.14"}, "11.4"},
		{domain.RuntimeRef{Engine: domain.Postgres, Version: "18.7"}, "18"},
		{domain.RuntimeRef{Engine: domain.Postgres, Version: "19.0"}, "19"},
		{domain.RuntimeRef{Engine: domain.Postgres, Version: "9.6.24"}, "9.6"},
		{domain.RuntimeRef{Engine: domain.Engine("oracle"), Version: "1.0"}, ""},
	}
	for _, tc := range cases {
		if got := domain.RuntimeSeries(tc.ref); got != tc.want {
			t.Errorf("RuntimeSeries(%s) = %q, want %q", tc.ref, got, tc.want)
		}
	}
}

func TestResolveSampleRuntime_系列優先と導入済み再利用と任意指定を解決する(t *testing.T) {
	my := func(v string) domain.RuntimeRef { return domain.RuntimeRef{Engine: domain.MySQL, Version: v} }
	pg := func(v string) domain.RuntimeRef { return domain.RuntimeRef{Engine: domain.Postgres, Version: v} }

	t.Run("既定は他系列が導入済みでもカタログの8.0系および18系最新を選ぶ", func(t *testing.T) {
		got, install, err := domain.ResolveSampleRuntime(
			domain.MySQL,
			nil,
			[]domain.RuntimeRef{my("5.7.44"), my("8.4.13")},
			[]domain.RuntimeRef{my("9.6.0"), my("8.4.13"), my("8.0.43"), my("8.0.46")},
		)
		if err != nil || !install || got != my("8.0.46") {
			t.Fatalf("mysql = (%s, %v, %v), want (mysql@8.0.46, true, nil)", got, install, err)
		}

		got, install, err = domain.ResolveSampleRuntime(
			domain.Postgres,
			nil,
			[]domain.RuntimeRef{pg("19.0"), pg("17.12")},
			[]domain.RuntimeRef{pg("19.0"), pg("18.6"), pg("18.7"), pg("17.12")},
		)
		if err != nil || !install || got != pg("18.7") {
			t.Fatalf("postgres = (%s, %v, %v), want (postgres@18.7, true, nil)", got, install, err)
		}
	})

	t.Run("同系列の適格ランタイムが導入済みなら新しく入れず再利用する", func(t *testing.T) {
		got, install, err := domain.ResolveSampleRuntime(
			domain.MySQL,
			nil,
			[]domain.RuntimeRef{my("8.0.43")},
			[]domain.RuntimeRef{my("8.0.46"), my("8.4.13")},
		)
		if err != nil || install || got != my("8.0.43") {
			t.Fatalf("mysql reuse = (%s, %v, %v), want (mysql@8.0.43, false, nil)", got, install, err)
		}

		got, install, err = domain.ResolveSampleRuntime(
			domain.MySQL,
			nil,
			[]domain.RuntimeRef{my("8.0.43"), my("8.0.46")},
			[]domain.RuntimeRef{my("8.0.46")},
		)
		if err != nil || install || got != my("8.0.46") {
			t.Fatalf("mysql multi = (%s, %v, %v), want (mysql@8.0.46, false, nil)", got, install, err)
		}

		got, install, err = domain.ResolveSampleRuntime(
			domain.Postgres,
			nil,
			[]domain.RuntimeRef{pg("18.6"), pg("19.0")},
			[]domain.RuntimeRef{pg("19.0"), pg("18.7")},
		)
		if err != nil || install || got != pg("18.6") {
			t.Fatalf("postgres reuse = (%s, %v, %v), want (postgres@18.6, false, nil)", got, install, err)
		}
	})

	t.Run("既定系列が無い場合のみ他の適格版へフォールバックし無ければErrRuntimeNotFound", func(t *testing.T) {
		got, install, err := domain.ResolveSampleRuntime(
			domain.MySQL,
			nil,
			[]domain.RuntimeRef{my("8.4.13")},
			[]domain.RuntimeRef{my("9.6.0"), my("8.4.13")},
		)
		if err != nil || install || got != my("8.4.13") {
			t.Fatalf("fallback installed = (%s, %v, %v), want (mysql@8.4.13, false, nil)", got, install, err)
		}

		got, install, err = domain.ResolveSampleRuntime(
			domain.MySQL,
			nil,
			[]domain.RuntimeRef{my("5.7.44")},
			[]domain.RuntimeRef{my("9.6.0"), my("8.4.13")},
		)
		if err != nil || !install || got != my("9.6.0") {
			t.Fatalf("fallback catalog = (%s, %v, %v), want (mysql@9.6.0, true, nil)", got, install, err)
		}

		if _, _, err := domain.ResolveSampleRuntime(domain.MySQL, nil, []domain.RuntimeRef{my("5.7.44")}, nil); !errors.Is(err, domain.ErrRuntimeNotFound) {
			t.Fatalf("err = %v, want ErrRuntimeNotFound", err)
		}
	})

	t.Run("任意指定が有効なら導入済み再利用またはカタログ導入し不正指定は拒否する", func(t *testing.T) {
		exp := my("8.4.13")
		got, install, err := domain.ResolveSampleRuntime(domain.MySQL, &exp, []domain.RuntimeRef{my("8.4.13")}, []domain.RuntimeRef{my("8.0.46")})
		if err != nil || install || got != exp {
			t.Fatalf("explicit installed = (%s, %v, %v), want (mysql@8.4.13, false, nil)", got, install, err)
		}

		got, install, err = domain.ResolveSampleRuntime(domain.MySQL, &exp, []domain.RuntimeRef{my("8.0.46")}, []domain.RuntimeRef{my("8.4.13")})
		if err != nil || !install || got != exp {
			t.Fatalf("explicit catalog = (%s, %v, %v), want (mysql@8.4.13, true, nil)", got, install, err)
		}

		missing := my("8.4.99")
		if _, _, err := domain.ResolveSampleRuntime(domain.MySQL, &missing, nil, []domain.RuntimeRef{my("8.0.46")}); !errors.Is(err, domain.ErrRuntimeNotFound) {
			t.Fatalf("explicit missing = %v, want ErrRuntimeNotFound", err)
		}

		mismatch := pg("18.7")
		if _, _, err := domain.ResolveSampleRuntime(domain.MySQL, &mismatch, nil, []domain.RuntimeRef{pg("18.7")}); !errors.Is(err, domain.ErrInvalidRuntime) {
			t.Fatalf("explicit mismatch = %v, want ErrInvalidRuntime", err)
		}

		unsuitable := my("5.7.44")
		if _, _, err := domain.ResolveSampleRuntime(domain.MySQL, &unsuitable, []domain.RuntimeRef{unsuitable}, nil); !errors.Is(err, domain.ErrInvalidRuntime) {
			t.Fatalf("explicit 5.7 = %v, want ErrInvalidRuntime", err)
		}

		other := domain.RuntimeRef{Engine: domain.Engine("clickhouse"), Version: "25.3.1"}
		if _, _, err := domain.ResolveSampleRuntime(domain.Engine("clickhouse"), &other, []domain.RuntimeRef{other}, nil); !errors.Is(err, domain.ErrInvalidRuntime) {
			t.Fatalf("explicit clickhouse = %v, want ErrInvalidRuntime", err)
		}
	})
}
