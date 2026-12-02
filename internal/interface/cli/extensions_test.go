package cli_test

import (
	"strings"
	"testing"
)

func TestRuntimeExtensionコマンドはAPI経由で一覧導入削除できる(t *testing.T) {
	api := newFakeAPI()
	api.answers["GET /v1/runtimes/postgres/18.7/extensions/available"] = map[string]any{
		"items": []any{
			map[string]any{"name": "pgvector", "version": "0.8.2", "compatible": true, "installed": true, "description": "Vector search"},
			map[string]any{"name": "pg_cron", "version": "1.6.7", "preload": true, "compatible": true},
			map[string]any{"name": "timescaledb", "compatible": false, "reason": "not published for PostgreSQL 19"},
		},
		"warnings": []any{"pgdg mirror notice"},
	}
	api.answers["GET /v1/runtimes/postgres/18.7/extensions"] = map[string]any{
		"items": []any{map[string]any{"name": "pgvector", "version": "0.8.2", "sql_names": []string{"vector"}}},
	}
	api.answers["POST /v1/runtimes/postgres/18.7/extensions"] = accepted("op_ext1", "runtime.extension.install")
	api.opStates = []map[string]any{{
		"id":    "op_ext1",
		"state": "succeeded",
		"result": map[string]any{
			"runtime":          "postgres@18.7",
			"extension":        "pg_cron",
			"status":           "installed",
			"preload":          []string{"pg_cron"},
			"restart_required": []string{"branch:dev"},
		},
	}}
	api.answers["DELETE /v1/runtimes/postgres/18.7/extensions/pgvector"] = nil

	if _, out, errOut := runAPI(t, api, "runtime", "extension", "available", "postgres@18.7"); !strings.Contains(out, "pgvector") || !strings.Contains(out, "0.8.2") || !strings.Contains(out, "not published") || !strings.Contains(errOut, "pgdg mirror notice") {
		t.Fatalf("available = out=%q err=%q", out, errOut)
	}
	if _, out, _ := runAPI(t, api, "runtime", "extension", "list", "postgres@18.7"); !strings.Contains(out, "pgvector") {
		t.Fatalf("list = %q", out)
	}
	if code, out, errOut := runAPI(t, api, "runtime", "extension", "install", "postgres@18.7", "pg_cron"); code != 0 || !strings.Contains(out, "pg_cron") || !strings.Contains(errOut, "branch:dev") {
		t.Fatalf("install = code=%d out=%q err=%q", code, out, errOut)
	}
	if code, out, _ := runAPI(t, api, "runtime", "extension", "remove", "postgres@18.7", "pgvector"); code != 0 || !strings.Contains(out, "pgvector") {
		t.Fatalf("remove = code=%d out=%q", code, out)
	}
	if code, _, errOut := runAPI(t, api, "runtime", "extension", "install", "postgres-bad", "pgvector"); code == 0 || !strings.Contains(errOut, "engine@version") {
		t.Fatalf("bad ref = %d %q", code, errOut)
	}

	// JSON output mode across available/list/install + failed op reporting.
	if code, out, _ := runAPI(t, api, "-o", "json", "runtime", "extension", "available", "postgres@18.7"); code != 0 || !strings.Contains(out, `"pgvector"`) {
		t.Fatalf("json available = %d %q", code, out)
	}
	if code, out, _ := runAPI(t, api, "-o", "json", "runtime", "extension", "list", "postgres@18.7"); code != 0 || !strings.Contains(out, `"pgvector"`) {
		t.Fatalf("json list = %d %q", code, out)
	}
	if code, out, _ := runAPI(t, api, "-o", "json", "runtime", "extension", "install", "postgres@18.7", "pg_cron"); code != 0 || !strings.Contains(out, `"pg_cron"`) {
		t.Fatalf("json install = %d %q", code, out)
	}
	api.opStates = []map[string]any{{
		"id":    "op_ext1",
		"state": "failed",
		"error": "missing dependency",
		"result": map[string]any{
			"runtime":   "postgres@18.7",
			"extension": "postgis",
			"status":    "failed",
			"code":      "runtime_incompatible",
			"error":     "missing dependency",
		},
	}}
	if code, _, _ := runAPI(t, api, "runtime", "extension", "install", "postgres@18.7", "postgis"); code == 0 {
		t.Fatal("expected failed extension install to exit non-zero")
	}
}

func TestClusterStatusJSONはnodeのextensionsを保持する(t *testing.T) {
	api := newFakeAPI()
	api.answers["GET /v1/cluster"] = map[string]any{
		"mode":   "cluster",
		"leader": "n1",
		"nodes": []any{
			map[string]any{
				"name":     "n1",
				"host":     "192.0.2.10",
				"runtimes": []string{"postgres@18.7"},
				"extensions": map[string]any{
					"postgres@18.7": []any{
						map[string]any{"name": "pgvector", "version": "0.8.2", "sql_names": []string{"vector"}},
					},
				},
			},
		},
	}
	code, out, errOut := runAPI(t, api, "-o", "json", "cluster", "status")
	if code != 0 {
		t.Fatalf("code=%d err=%s", code, errOut)
	}
	if !strings.Contains(out, `"pgvector"`) || !strings.Contains(out, `"extensions"`) {
		t.Fatalf("expected extensions in cluster status json, got:\n%s", out)
	}
}
