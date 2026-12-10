package cli_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/db-branch/db-branch/internal/interface/cli"
)

func TestConfigEngine_既定設定の表示と更新とクリアができる(t *testing.T) {
	t.Run("show_text_and_json", func(t *testing.T) {
		api := newFakeAPI()
		api.answers["GET /v1/settings"] = map[string]any{
			"items": []map[string]any{
				{
					"scope": "core",
					"settings": []map[string]any{
						{"key": "config.mysql", "value": "sql_mode = STRICT_TRANS_TABLES"},
						{"key": "config.postgres", "value": ""},
					},
				},
			},
		}

		code, out, errOut := runAPI(t, api, "config", "engine", "show", "mysql")
		if code != 0 {
			t.Fatalf("exit %d: %s", code, errOut)
		}
		if !strings.Contains(out, "sql_mode = STRICT_TRANS_TABLES") {
			t.Errorf("out = %q", out)
		}

		code, out, errOut = runAPI(t, api, "config", "engine", "show", "postgres")
		if code != 0 {
			t.Fatalf("exit %d: %s", code, errOut)
		}
		if !strings.Contains(out, "(none)") {
			t.Errorf("empty show = %q, want (none)", out)
		}

		code, out, errOut = runAPI(t, api, "-o", "json", "config", "engine", "show", "mysql")
		if code != 0 {
			t.Fatalf("json exit %d: %s", code, errOut)
		}
		if !strings.Contains(out, `"engine": "mysql"`) || !strings.Contains(out, `"key": "config.mysql"`) {
			t.Errorf("json out = %q", out)
		}
	})

	t.Run("set_file_stdin_clear_json", func(t *testing.T) {
		api := newFakeAPI()
		api.answers["PUT /v1/settings/core"] = map[string]any{
			"scope":    "core",
			"notice":   "Settings saved. Existing running bases and branches keep their current settings until recreated or started.",
			"warnings": []string{"line 1 overridden by module"},
		}
		cfgFile := filepath.Join(t.TempDir(), "my.cnf")
		if err := os.WriteFile(cfgFile, []byte("max_connections = 250\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		code, out, errOut := runAPI(t, api, "config", "engine", "set", "mariadb", "--file", cfgFile)
		if code != 0 {
			t.Fatalf("set --file exit %d: %s", code, errOut)
		}
		body := api.bodies["PUT /v1/settings/core"].(map[string]any)
		vals := body["values"].(map[string]string)
		if vals["config.mariadb"] != "max_connections = 250\n" {
			t.Errorf("values = %#v", vals)
		}
		if !strings.Contains(out, "Settings saved") || !strings.Contains(errOut, "overridden by module") {
			t.Errorf("out=%q errOut=%q", out, errOut)
		}

		// Stdin with --file -
		var stdinOut, stdinErr bytes.Buffer
		app := cli.App{
			Version: "test",
			Stdin:   strings.NewReader("work_mem = '32MB'\n"),
			Stdout:  &stdinOut,
			Stderr:  &stdinErr,
			Client:  func(string) cli.Client { return api },
		}
		if code := app.Run(context.Background(), []string{"--config", filepath.Join(t.TempDir(), "none.toml"), "config", "engine", "set", "postgres", "--file", "-"}); code != 0 {
			t.Fatalf("stdin exit %d: %s", code, stdinErr.String())
		}
		vals = api.bodies["PUT /v1/settings/core"].(map[string]any)["values"].(map[string]string)
		if vals["config.postgres"] != "work_mem = '32MB'\n" {
			t.Errorf("stdin values = %#v", vals)
		}

		// --clear + -o json
		code, out, errOut = runAPI(t, api, "-o", "json", "config", "engine", "set", "mysql", "--clear")
		if code != 0 {
			t.Fatalf("clear exit %d: %s", code, errOut)
		}
		vals = api.bodies["PUT /v1/settings/core"].(map[string]any)["values"].(map[string]string)
		if vals["config.mysql"] != "" {
			t.Errorf("clear values = %#v", vals)
		}
		if !strings.Contains(out, `"warnings"`) {
			t.Errorf("json out = %q", out)
		}
	})

	t.Run("validation_errors", func(t *testing.T) {
		api := newFakeAPI()
		cases := [][]string{
			{"config", "engine", "show", "sqlite"},
			{"config", "engine", "set", "sqlite", "--clear"},
			{"config", "engine", "set", "mysql"},
			{"config", "engine", "set", "mysql", "--file", "/tmp/a", "--clear"},
			{"config", "engine", "set", "mysql", "--file", filepath.Join(t.TempDir(), "missing.cnf")},
		}
		for _, args := range cases {
			if code, _, _ := runAPI(t, api, args...); code == 0 {
				t.Errorf("%v unexpectedly succeeded", args)
			}
		}
		// Nil Stdin with --file -
		var out, errOut bytes.Buffer
		app := cli.App{Version: "test", Stdout: &out, Stderr: &errOut, Client: func(string) cli.Client { return api }}
		if code := app.Run(context.Background(), []string{"--config", filepath.Join(t.TempDir(), "none.toml"), "config", "engine", "set", "mysql", "--file", "-"}); code == 0 {
			t.Errorf("nil stdin unexpectedly succeeded")
		}
		bigFile := filepath.Join(t.TempDir(), "big.cnf")
		if err := os.WriteFile(bigFile, bytes.Repeat([]byte("a"), 256*1024+1), 0o644); err != nil {
			t.Fatal(err)
		}
		if code, _, _ := runAPI(t, api, "config", "engine", "set", "mysql", "--file", bigFile); code == 0 {
			t.Errorf("oversized file unexpectedly succeeded")
		}
	})
}

func TestBaseAndBranchConfig_ベースとブランチの設定を表示および更新できる(t *testing.T) {
	t.Run("base_config_show_and_set", func(t *testing.T) {
		api := newFakeAPI()
		api.answers["GET /v1/bases/prod/config"] = map[string]any{
			"engine":          "mysql",
			"runtime":         "mysql:8.4",
			"engine_override": "",
			"base_override":   "max_connections = 300\nsql_mode = STRICT_ALL_TABLES",
			"effective": []map[string]any{
				{"key": "max_connections", "value": "300", "line": "max_connections = 300", "layer": "base"},
				{"key": "sql_mode", "value": "NO_ENGINE_SUBSTITUTION", "line": "sql_mode = NO_ENGINE_SUBSTITUTION", "layer": "module"},
			},
			"warnings": []string{"sql_mode overridden by module"},
		}
		api.answers["PUT /v1/bases/prod/config"] = map[string]any{
			"engine":          "mysql",
			"runtime":         "mysql:8.4",
			"base_override":   "max_connections = 300",
			"effective":       []map[string]any{{"key": "max_connections", "value": "300", "line": "max_connections = 300", "layer": "base"}},
			"warnings":        []string{"warn-1"},
			"notice":          "Base config saved.",
		}

		code, out, errOut := runAPI(t, api, "base", "config", "show", "prod")
		if code != 0 {
			t.Fatalf("base config show exit %d: %s", code, errOut)
		}
		for _, want := range []string{"max_connections", "300", "base", "module"} {
			if !strings.Contains(out, want) {
				t.Errorf("out missing %q: %s", want, out)
			}
		}
		if !strings.Contains(errOut, "overridden by module") {
			t.Errorf("errOut = %q", errOut)
		}

		code, out, errOut = runAPI(t, api, "-o", "json", "base", "config", "show", "prod")
		if code != 0 || !strings.Contains(out, `"base_override"`) {
			t.Fatalf("json show code=%d out=%q err=%q", code, out, errOut)
		}

		cfgFile := filepath.Join(t.TempDir(), "base.cnf")
		if err := os.WriteFile(cfgFile, []byte("max_connections = 300\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		code, out, errOut = runAPI(t, api, "base", "config", "set", "prod", "--file", cfgFile)
		if code != 0 {
			t.Fatalf("base config set exit %d: %s", code, errOut)
		}
		if body := api.bodies["PUT /v1/bases/prod/config"].(map[string]any); body["config_override"] != "max_connections = 300\n" {
			t.Errorf("PUT body = %#v", body)
		}
		if !strings.Contains(out, "Base config saved.") || !strings.Contains(errOut, "warn-1") {
			t.Errorf("set out=%q err=%q", out, errOut)
		}

		code, out, errOut = runAPI(t, api, "-o", "json", "base", "config", "set", "prod", "--clear")
		if code != 0 {
			t.Fatalf("base config clear exit %d: %s", code, errOut)
		}
		if body := api.bodies["PUT /v1/bases/prod/config"].(map[string]any); body["config_override"] != "" {
			t.Errorf("clear body = %#v", body)
		}
		if !strings.Contains(out, `"notice"`) {
			t.Errorf("json set out = %q", out)
		}

		// Errors
		for _, args := range [][]string{
			{"base", "config", "show", "INVALID!"},
			{"base", "config", "set", "prod"},
			{"base", "config", "set", "prod", "--file", cfgFile, "--clear"},
		} {
			if code, _, _ := runAPI(t, api, args...); code == 0 {
				t.Errorf("%v unexpectedly succeeded", args)
			}
		}
	})

	t.Run("branch_config_show", func(t *testing.T) {
		api := newFakeAPI()
		api.answers["GET /v1/branches/feat/config"] = map[string]any{
			"engine":  "postgres",
			"runtime": "postgres:18.7",
			"effective": []map[string]any{
				{"key": "work_mem", "value": "32MB", "line": "work_mem = '32MB'", "layer": "base"},
			},
			"warnings": []string{"branch warn"},
		}

		code, out, errOut := runAPI(t, api, "branch", "config", "show", "alice/feat")
		if code != 0 {
			t.Fatalf("branch config show exit %d: %s", code, errOut)
		}
		if !strings.Contains(out, "work_mem") || !strings.Contains(out, "32MB") || !strings.Contains(out, "base") {
			t.Errorf("out = %q", out)
		}
		if !strings.Contains(errOut, "branch warn") {
			t.Errorf("errOut = %q", errOut)
		}

		code, out, errOut = runAPI(t, api, "-o", "json", "branch", "config", "show", "feat")
		if code != 0 || !strings.Contains(out, `"work_mem"`) {
			t.Fatalf("json branch show code=%d out=%q err=%q", code, out, errOut)
		}

		// Empty effective & non-core scope & API errors & fallback notice
		api2 := newFakeAPI()
		api2.answers["GET /v1/settings"] = map[string]any{
			"items": []map[string]any{
				{"scope": "audit", "settings": []map[string]any{{"key": "config.mysql", "value": "x"}}},
			},
		}
		code, out, _ = runAPI(t, api2, "config", "engine", "show", "mysql")
		if code != 0 || !strings.Contains(out, "(none)") {
			t.Errorf("non-core show code=%d out=%q", code, out)
		}
		api2.answers["PUT /v1/settings/core"] = map[string]any{"scope": "core"}
		code, out, _ = runAPI(t, api2, "config", "engine", "set", "mysql", "--clear")
		if code != 0 || !strings.Contains(out, "Engine default configuration updated.") {
			t.Errorf("fallback notice out=%q", out)
		}
		api2.answers["GET /v1/branches/empty/config"] = map[string]any{"effective": []any{}}
		code, out, _ = runAPI(t, api2, "branch", "config", "show", "empty")
		if code != 0 || !strings.Contains(out, "(no effective entries)") {
			t.Errorf("empty effective out=%q", out)
		}
		api2.answers["GET /v1/bases/empty/config"] = map[string]any{"base_override": "", "effective": []any{}}
		code, out, _ = runAPI(t, api2, "base", "config", "show", "empty")
		if code != 0 || !strings.Contains(out, "(none)") || !strings.Contains(out, "(no effective entries)") {
			t.Errorf("empty base show out=%q", out)
		}
		for _, args := range [][]string{
			{"config", "engine", "show", "mariadb"}, // 404
			{"config", "engine", "set", "mariadb", "--clear"}, // 404
			{"base", "config", "show", "missing"},
			{"base", "config", "set", "missing", "--clear"},
			{"branch", "config", "show", "missing"},
		} {
			api2.answers["GET /v1/settings"] = nil
			delete(api2.answers, "GET /v1/settings")
			delete(api2.answers, "PUT /v1/settings/core")
			if code, _, _ := runAPI(t, api2, args...); code == 0 {
				t.Errorf("%v unexpectedly succeeded on missing endpoint", args)
			}
		}
	})
}
