package domain_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/db-branch/db-branch/internal/domain"
)

func TestModule_名前とパッケージ(t *testing.T) {
	if (domain.ModuleSpec{Name: "proxysql"}).Package() != "db-branch-proxysql" {
		t.Error("package name")
	}
	for _, bad := range []string{"", "Proxy", "-x", "a b", "x;rm", "averyveryveryverylongmodulenameabc"} {
		if !errors.Is(domain.ValidModuleName(bad), domain.ErrInvalidModule) {
			t.Errorf("%q accepted", bad)
		}
	}
	if err := domain.ValidModuleName("audit-s3"); err != nil {
		t.Error(err)
	}
}

func TestPendingModules_欲しいのに読み込まれていないものだけ(t *testing.T) {
	specs := []domain.ModuleSpec{{Name: "proxysql", Wanted: true}, {Name: "auth", Wanted: true}, {Name: "old", Wanted: false}}
	got := domain.PendingModules(specs, []string{"proxysql", "audit-file"})
	if len(got) != 1 || got[0] != "auth" {
		t.Errorf("pending = %v", got)
	}
}

func TestProtocolModuleForget_プロトコル22が予約されている(t *testing.T) {
	if domain.ProtocolModuleForget != 22 {
		t.Errorf("ProtocolModuleForget = %d, want 22", domain.ProtocolModuleForget)
	}
	var _ interface {
		DeleteModule(context.Context, string) error
	} = (domain.ModuleStore)(nil)
}

func TestDefaultListedModules_既定はaudit_auth_history_proxysql(t *testing.T) {
	got := domain.DefaultListedModules()
	want := []string{"audit", "auth", "history", "proxysql", "tunnel"}
	if len(got) != len(want) {
		t.Fatalf("DefaultListedModules() = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("DefaultListedModules()[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	if domain.DefaultListedModulesSetting != "audit,auth,history,proxysql,tunnel" {
		t.Errorf("DefaultListedModulesSetting = %q", domain.DefaultListedModulesSetting)
	}
}

func TestValidateListedModules_カンマ区切りのモジュール名とアスタリスクだけを許す(t *testing.T) {
	for _, ok := range []string{"*", "audit", "audit, auth, history, proxysql", "audit,diff", " * "} {
		if err := domain.ValidateListedModules(ok); err != nil {
			t.Errorf("ValidateListedModules(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"", "   ", "audit,", ",audit", "audit,,auth", "Bad", "rt-clickhouse", "audit,Bad"} {
		if err := domain.ValidateListedModules(bad); err == nil {
			t.Errorf("ValidateListedModules(%q) = nil, want error", bad)
		}
	}
}

func TestFilterListedModules_既定_変更_アスタリスクで絞り込む(t *testing.T) {
	avail := map[string]string{
		"anon":            "Anonymize",
		"audit":           "Audit trail",
		"auth":            "Auth",
		"diff":            "Diff",
		"fsx":             "FSx",
		"greenmask":       "Greenmask",
		"greenmask-mysql": "Greenmask MySQL",
		"history":         "History",
		"masking":         "Masking",
		"proxysql":        "ProxySQL",
	}

	// Empty setting falls back to the default 4 modules.
	def := domain.FilterListedModules(avail, "")
	if len(def) != 4 || def["audit"] == "" || def["auth"] == "" || def["history"] == "" || def["proxysql"] == "" || def["diff"] != "" || def["anon"] != "" {
		t.Errorf("default filter = %v", def)
	}

	// Custom list (with spaces around commas). A discontinued module is never listed; fsx is offered.
	custom := domain.FilterListedModules(avail, "audit, fsx, diff")
	if len(custom) != 2 || custom["audit"] != "Audit trail" || custom["fsx"] != "FSx" {
		t.Errorf("custom filter = %v", custom)
	}

	// Wildcard returns every available module that is still offered.
	all := domain.FilterListedModules(avail, "*")
	if len(all) != 5 || all["masking"] != "" || all["fsx"] != "FSx" || all["proxysql"] == "" {
		t.Errorf("wildcard = %v, want the 5 modules still offered", all)
	}
	// Returned map is a fresh copy, not aliasing avail.
	all["audit"] = "mutated"
	if avail["audit"] != "Audit trail" {
		t.Errorf("FilterListedModules mutated input map")
	}

	// Unparseable stored setting safely returns empty map instead of panicking.
	if empty := domain.FilterListedModules(avail, ",,,"); len(empty) != 0 {
		t.Errorf("broken setting = %v, want empty", empty)
	}
}

func TestIsBetaModule_既定4つ以外はベータと判定する(t *testing.T) {
	for _, stable := range domain.DefaultListedModules() {
		if domain.IsBetaModule(stable) {
			t.Errorf("IsBetaModule(%q) = true, want false", stable)
		}
	}
	for _, beta := range []string{"anon", "diff", "fsx", "greenmask", "greenmask-mysql", "masking", "rt-clickhouse"} {
		if !domain.IsBetaModule(beta) {
			t.Errorf("IsBetaModule(%q) = false, want true", beta)
		}
	}
}

func TestCheckModuleOffered_提供終了のモジュールだけ理由付きで断る(t *testing.T) {
	for _, name := range []string{"anon", "greenmask", "greenmask-mysql", "masking", "diff"} {
		err := domain.CheckModuleOffered(name)
		if !errors.Is(err, domain.ErrModuleDiscontinued) || !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), domain.DiscontinuedSince) {
			t.Errorf("CheckModuleOffered(%q) = %v", name, err)
		}
		if !domain.IsDiscontinuedModule(name) {
			t.Errorf("IsDiscontinuedModule(%q) = false", name)
		}
	}
	for _, name := range []string{"audit", "auth", "history", "proxysql", "fsx", "rt-clickhouse", "greenmask2"} {
		if err := domain.CheckModuleOffered(name); err != nil {
			t.Errorf("CheckModuleOffered(%q) = %v", name, err)
		}
		if domain.IsDiscontinuedModule(name) {
			t.Errorf("IsDiscontinuedModule(%q) = true", name)
		}
	}
	if got := domain.DiscontinuedModules(); !reflect.DeepEqual(got, []string{"anon", "diff", "greenmask", "greenmask-mysql", "masking"}) {
		t.Errorf("DiscontinuedModules = %v", got)
	}
}
