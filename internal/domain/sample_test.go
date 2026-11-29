package domain_test

import (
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

	if _, ok := domain.SampleSQL(domain.Engine("oracle")); ok {
		t.Errorf("SampleSQL(oracle) unexpectedly succeeded")
	}
}

func TestSampleRuntimeSuitable_MySQL5系を除外し8系以上とPostgreSQLを許可する(t *testing.T) {
	cases := []struct {
		ref  domain.RuntimeRef
		want bool
	}{
		{domain.RuntimeRef{Engine: domain.MySQL, Version: "8.4.13"}, true},
		{domain.RuntimeRef{Engine: domain.MySQL, Version: "8.0.46"}, true},
		{domain.RuntimeRef{Engine: domain.MySQL, Version: "9.6.0"}, true},
		{domain.RuntimeRef{Engine: domain.MySQL, Version: "5.7.44"}, false},
		{domain.RuntimeRef{Engine: domain.MySQL, Version: "5.6.51"}, false},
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
