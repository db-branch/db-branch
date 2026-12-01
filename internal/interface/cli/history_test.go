package cli_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestBranchHistory_記録されたトランザクション一覧を表とJSONで出しページング案内する(t *testing.T) {
	api := newFakeAPI()
	const g1 = "bcbb7a9f-de9f-11f1-b6b1-bc24113d770e:12"
	const g2 = "bcbb7a9f-de9f-11f1-b6b1-bc24113d770e:11"
	api.answers["GET /v1/ext/history/branches/x/events?limit=2"] = map[string]any{
		"line":     1,
		"recorded": true,
		"items": []any{
			map[string]any{
				"gtid": g1, "time": "2026-11-12T10:12:00Z", "sql": "insert into d.t values (12)",
				"inserted": 1, "tables": []any{map[string]any{"name": "d.t", "inserted": 1}},
			},
			map[string]any{
				"gtid": g2, "time": "2026-11-12T10:11:00Z", "sql": "alter table d.t add column y int",
				"ddl": true, "tables": []any{},
			},
			map[string]any{
				"gtid": "bcbb7a9f-de9f-11f1-b6b1-bc24113d770e:10", "time": "2026-11-12T10:10:00Z",
				"sql": strings.Repeat("a", 90), "updated": 2, "deleted": 3, "tables": []any{},
			},
			map[string]any{
				"gtid": "bcbb7a9f-de9f-11f1-b6b1-bc24113d770e:9", "time": "2026-11-12T10:09:00Z",
				"sql": "commit", "tables": []any{},
			},
		},
		"next_before": g2,
		"retention":   "168h0m0s",
	}

	code, out, errOut := runAPI(t, api, "branch", "history", "alice/x", "--limit", "2")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	for _, want := range []string{"GTID", "TIME", "ROWS", "STATEMENT", g1, "+1", "d.t", "insert into d.t values (12)", "schema", "alter table d.t", "~2 -3", "no rows", "…"} {
		if !strings.Contains(out, want) {
			t.Errorf("table lacks %q:\n%s", want, out)
		}
	}
	if !strings.Contains(errOut, "--before "+g2) || !strings.Contains(errOut, "--line 1") {
		t.Errorf("pagination hint missing in stderr: %q", errOut)
	}

	// JSON output and explicit line/before/inherited flags.
	api.answers["GET /v1/ext/history/branches/x/events?before=bcbb7a9f-de9f-11f1-b6b1-bc24113d770e%3A11&limit=100&line=0&own=false"] = map[string]any{
		"line": 0, "recorded": true, "items": []any{}, "next_before": nil, "retention": "168h0m0s",
	}
	code, out, errOut = runAPI(t, api, "branch", "history", "x", "--line", "0", "--before", g2, "--inherited", "-o", "json")
	if code != 0 {
		t.Fatalf("json exit %d: %s", code, errOut)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(out), &parsed); err != nil || parsed["line"] != float64(0) {
		t.Errorf("json = %q (%v)", out, err)
	}
}

func TestBranchHistory_未記録や空や不正な引数を扱う(t *testing.T) {
	api := newFakeAPI()
	api.answers["GET /v1/ext/history/branches/plain/events?limit=100"] = map[string]any{
		"line": 0, "recorded": false, "items": []any{}, "next_before": nil,
	}
	code, out, _ := runAPI(t, api, "branch", "history", "plain")
	if code != 0 || !strings.Contains(out, "not recorded") {
		t.Errorf("unrecorded: %d %q", code, out)
	}

	api.answers["GET /v1/ext/history/branches/empty/events?limit=100"] = map[string]any{
		"line": 0, "recorded": true, "items": []any{}, "next_before": nil,
	}
	code, out, _ = runAPI(t, api, "branch", "history", "empty")
	if code != 0 || !strings.Contains(out, "No recorded transactions") {
		t.Errorf("empty: %d %q", code, out)
	}

	for _, args := range [][]string{
		{"branch", "history", "x", "--limit", "0"},
		{"branch", "history", "x", "--limit", "501"},
		{"branch", "history", "x", "--line", "-1"},
		{"branch", "history", "missing"},
	} {
		if code, _, _ := runAPI(t, api, args...); code == 0 {
			t.Errorf("%v should fail", args)
		}
	}
}

func TestBranchRestore_GTIDや時刻指定で復元できドライランでプレビューできる(t *testing.T) {
	const g = "bcbb7a9f-de9f-11f1-b6b1-bc24113d770e:8"
	api := newFakeAPI()
	api.answers["GET /v1/branches/x"] = map[string]any{"name": "x", "node": "n1"}
	api.answers["GET /v1/ext/history/status?node=n1"] = map[string]any{
		"record_all":   false,
		"licensed":     true,
		"capabilities": []string{"restore_dry_run"},
	}
	api.answers["POST /v1/ext/history/branches/x/restore"] = map[string]any{
		"dry_run": true, "line": 0, "base": "c1", "base_gtid": "bcbb7a9f-de9f-11f1-b6b1-bc24113d770e:5",
		"replay": 3, "gtid": g, "time": "2026-11-12T10:08:00Z", "sql": "insert into d.t values (8)",
	}
	code, out, errOut := runAPI(t, api, "branch", "restore", "x", "--gtid", g, "--line", "0", "--dry-run")
	if code != 0 {
		t.Fatalf("dry-run exit %d: %s", code, errOut)
	}
	body := api.bodies["POST /v1/ext/history/branches/x/restore"].(map[string]any)
	if body["gtid"] != g || body["line"] != 0 || body["dry_run"] != true {
		t.Errorf("body = %v", body)
	}
	for _, want := range []string{"Dry run", "c1", "3", g, "insert into d.t values (8)"} {
		if !strings.Contains(out, want) {
			t.Errorf("dry-run output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(errOut, "not saved") {
		t.Errorf("dry-run must not warn about replacing state: %q", errOut)
	}

	// JSON dry-run output.
	code, out, errOut = runAPI(t, api, "branch", "restore", "x", "--time", "2026-11-12T10:08:30Z", "--dry-run", "-o", "json")
	if code != 0 {
		t.Fatalf("dry-run json exit %d: %s", code, errOut)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(out), &parsed); err != nil || parsed["dry_run"] != true {
		t.Errorf("json = %q (%v)", out, err)
	}

	// Actual --time restore polls operation and warns on stderr.
	api2 := newFakeAPI()
	api2.answers["POST /v1/ext/history/branches/x/restore"] = accepted("op_9", "history.restore")
	api2.opStates = []map[string]any{
		{"id": "op_9", "state": "running", "phase": "replaying"},
		{"id": "op_9", "state": "succeeded"},
	}
	code, out, errOut = runAPI(t, api2, "branch", "restore", "x", "--time", "2026-11-12T10:08:30Z")
	if code != 0 {
		t.Fatalf("restore exit %d: %s", code, errOut)
	}
	if !strings.Contains(errOut, "not saved") || !strings.Contains(errOut, "replaying") || !strings.Contains(out, "Restored x") {
		t.Errorf("out=%q err=%q", out, errOut)
	}

	// --no-wait and dry-run API failure.
	code, out, _ = runAPI(t, api2, "branch", "restore", "x", "--gtid", g, "--no-wait")
	if code != 0 || strings.TrimSpace(out) != "op_9" {
		t.Errorf("no-wait: %d %q", code, out)
	}
	if code, _, _ = runAPI(t, newFakeAPI(), "branch", "restore", "x", "--gtid", g, "--dry-run"); code == 0 {
		t.Error("expected error when API fails")
	}
}

func TestBranchRestore_引数の組み合わせ不正を拒否する(t *testing.T) {
	api := newFakeAPI()
	for _, args := range [][]string{
		{"branch", "restore", "x"},
		{"branch", "restore", "x", "c1", "--gtid", "u:1"},
		{"branch", "restore", "x", "--gtid", "u:1", "--time", "2026-11-12T10:00:00Z"},
		{"branch", "restore", "x", "c1", "--dry-run"},
		{"branch", "restore", "x", "c1", "--line", "0"},
		{"branch", "restore", "x", "--gtid", "u:1", "--line", "-1"},
		{"branch", "restore", "x", "--time", "not-a-time"},
		{"branch", "restore", "x", "c1", "--gtid", ""},
		{"branch", "restore", "x", "--time", ""},
	} {
		if code, _, _ := runAPI(t, api, args...); code == 0 {
			t.Errorf("%v should fail", args)
		}
	}
}

func TestBranchRestore_古いモジュールではdry_runを呼ばず理由を出して止める(t *testing.T) {
	const g = "bcbb7a9f-de9f-11f1-b6b1-bc24113d770e:8"

	// Old 0.1.5 module: /status returns 200 without capabilities.
	for _, args := range [][]string{
		{"branch", "restore", "x", "--gtid", g, "--dry-run"},
		{"branch", "restore", "x", "--time", "2026-11-12T10:08:30Z", "--dry-run"},
	} {
		oldAPI := newFakeAPI()
		oldAPI.answers["GET /v1/branches/x"] = map[string]any{"name": "x", "node": "n2"}
		oldAPI.answers["GET /v1/ext/history/status?node=n2"] = map[string]any{
			"record_all": false, "licensed": true, "engines": []string{"mysql"},
		}
		oldAPI.answers["POST /v1/ext/history/branches/x/restore"] = accepted("op_should_not_run", "history.restore")
		code, _, errOut := runAPI(t, oldAPI, args...)
		if code == 0 {
			t.Fatalf("%v: expected failure on old history module", args)
		}
		if !strings.Contains(errOut, "does not support restore preview") || !strings.Contains(errOut, "update") {
			t.Errorf("%v: stderr = %q", args, errOut)
		}
		if slices.Contains(oldAPI.requests, "POST /v1/ext/history/branches/x/restore") {
			t.Fatalf("%v: must NOT POST /restore when restore_dry_run capability is absent: %v", args, oldAPI.requests)
		}
	}

	// Status check error must also stop before POST /restore.
	errAPI := newFakeAPI()
	errAPI.answers["GET /v1/branches/x"] = map[string]any{"name": "x", "node": "n2"}
	code, _, errOut := runAPI(t, errAPI, "branch", "restore", "x", "--gtid", g, "--dry-run")
	if code == 0 || !strings.Contains(errOut, "update") {
		t.Errorf("status error: code=%d err=%q", code, errOut)
	}
	if slices.Contains(errAPI.requests, "POST /v1/ext/history/branches/x/restore") {
		t.Fatalf("must NOT POST /restore on status error: %v", errAPI.requests)
	}

	// Branch lookup error must NOT fall back to an unscoped node status check.
	branchErrAPI := newFakeAPI()
	branchErrAPI.answers["GET /v1/ext/history/status"] = map[string]any{"capabilities": []string{"restore_dry_run"}}
	branchErrAPI.answers["POST /v1/ext/history/branches/x/restore"] = accepted("op_should_not_run", "history.restore")
	code, _, errOut = runAPI(t, branchErrAPI, "branch", "restore", "x", "--gtid", g, "--dry-run")
	if code == 0 || !strings.Contains(errOut, "dry-run check failed") {
		t.Errorf("branch error: code=%d err=%q", code, errOut)
	}
	if slices.Contains(branchErrAPI.requests, "GET /v1/ext/history/status") || slices.Contains(branchErrAPI.requests, "POST /v1/ext/history/branches/x/restore") {
		t.Fatalf("must stop immediately when branch lookup fails: %v", branchErrAPI.requests)
	}

	// Non-dry-run restore continues to work against old 0.1.5 modules.
	realOld := newFakeAPI()
	realOld.answers["POST /v1/ext/history/branches/x/restore"] = accepted("op_old", "history.restore")
	realOld.opStates = []map[string]any{{"id": "op_old", "state": "succeeded"}}
	code, out, errOut := runAPI(t, realOld, "branch", "restore", "x", "--gtid", g)
	if code != 0 || !strings.Contains(out, "Restored x") {
		t.Fatalf("real restore on old module: code=%d out=%q err=%q", code, out, errOut)
	}
}
