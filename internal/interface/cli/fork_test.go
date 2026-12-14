package cli_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBranchFork_既存ブランチから子ブランチをフォークして表示する(t *testing.T) {
	api := newFakeAPI()
	api.answers["POST /v1/branches/parent/fork"] = accepted("op_fk", "branch.fork")
	api.opStates = []map[string]any{
		{"id": "op_fk", "state": "running", "phase": "cloning"},
		{"id": "op_fk", "state": "succeeded"},
	}
	api.answers["GET /v1/branches/child"] = map[string]any{
		"name": "child", "status": "ready", "base": "prod", "snapshot": "s1",
		"parent_branch": "parent", "parent_snapshot": "ckpt-cp1",
		"runtime": "mysql@8.4.13", "base_runtime": "mysql@8.4.13", "node": "node1",
		"connection": map[string]any{"host": "192.0.2.10", "port": 40002, "user": "child"},
	}

	sqlFile := filepath.Join(t.TempDir(), "init.sql")
	if err := os.WriteFile(sqlFile, []byte("DELETE FROM tmp;"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := runAPI(t, api, "branch", "fork", "alice/parent", "child",
		"--checkpoint", "cp1", "--clean", "--init-file", sqlFile, "--ttl", "24h",
		"--node", "node1", "--owner", "sso:alice", "--access", "open", "--record")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	body := api.bodies["POST /v1/branches/parent/fork"].(map[string]any)
	if body["name"] != "child" || body["checkpoint"] != "cp1" || body["clean"] != true ||
		body["init_sql"] != "DELETE FROM tmp;" || body["ttl"] != "24h" || body["node"] != "node1" ||
		body["owner"] != "sso:alice" || body["access"] != "open" || body["record"] != true {
		t.Fatalf("body = %#v", body)
	}
	if !strings.Contains(out, "Parent:") || !strings.Contains(out, "parent @ ckpt-cp1") {
		t.Errorf("show output lacks parent info:\n%s", out)
	}
}

func TestBranchFork_noWaitと入力バリデーション(t *testing.T) {
	api := newFakeAPI()
	api.answers["POST /v1/branches/parent/fork"] = accepted("op_fk2", "branch.fork")
	code, out, errOut := runAPI(t, api, "branch", "fork", "parent", "child", "--no-wait", "--init-sql", "SELECT 1;")
	if code != 0 || strings.TrimSpace(out) != "op_fk2" {
		t.Fatalf("no-wait: exit=%d out=%q err=%q", code, out, errOut)
	}
	// Invalid source name, invalid target name, invalid access, missing init-file.
	for _, args := range [][]string{
		{"branch", "fork", "BAD", "child"},
		{"branch", "fork", "parent", "BAD"},
		{"branch", "fork", "parent", "child", "--access", "public"},
		{"branch", "fork", "parent", "child", "--init-file", "/nonexistent/init.sql"},
	} {
		if code, _, _ := runAPI(t, api, args...); code == 0 {
			t.Errorf("args %v: want non-zero exit", args)
		}
	}
}

func TestBranchFork_AtとGTID指定とDryRunと排他チェック(t *testing.T) {
	api := newFakeAPI()
	api.answers["POST /v1/branches/parent/fork"] = accepted("op_fkat", "branch.fork")
	api.opStates = []map[string]any{{"id": "op_fkat", "state": "succeeded"}}
	api.answers["GET /v1/branches/child-at"] = map[string]any{
		"name": "child-at", "status": "ready", "base": "prod", "snapshot": "s1",
		"parent_branch": "parent", "parent_snapshot": "ckpt-c1",
		"runtime": "mysql@8.4.13", "base_runtime": "mysql@8.4.13", "node": "node1",
		"connection": map[string]any{"host": "192.0.2.10", "port": 40002, "user": "child-at"},
	}

	code, _, errOut := runAPI(t, api, "branch", "fork", "parent", "child-at",
		"--gtid", "bcbb7a9f-de9f-11f1-b6b1-bc24113d770e:8", "--before", "--line", "0", "--ttl", "4h")
	if code != 0 {
		t.Fatalf("fork --gtid --before exit=%d err=%s", code, errOut)
	}
	body := api.bodies["POST /v1/branches/parent/fork"].(map[string]any)
	if body["name"] != "child-at" || body["gtid"] != "bcbb7a9f-de9f-11f1-b6b1-bc24113d770e:8" ||
		body["before"] != true || body["line"] != 0 || body["ttl"] != "4h" {
		t.Fatalf("gtid before body = %#v", body)
	}

	// --after omits before (default).
	api.answers["GET /v1/branches/child-after"] = api.answers["GET /v1/branches/child-at"]
	code, _, errOut = runAPI(t, api, "branch", "fork", "parent", "child-after",
		"--gtid", "bcbb7a9f-de9f-11f1-b6b1-bc24113d770e:8", "--after")
	if code != 0 {
		t.Fatalf("fork --gtid --after exit=%d err=%s", code, errOut)
	}
	body = api.bodies["POST /v1/branches/parent/fork"].(map[string]any)
	if _, hasBefore := body["before"]; hasBefore {
		t.Errorf("--after must not set before=true: %#v", body)
	}

	// --at with --dry-run (even without <new-name>) prints preview without waiting on operation.
	dryAPI := newFakeAPI()
	dryAPI.answers["POST /v1/branches/parent/fork"] = map[string]any{
		"dry_run": true, "line": 0, "base": "c1", "base_gtid": "bcbb7a9f-de9f-11f1-b6b1-bc24113d770e:5",
		"replay": 2, "gtid": "bcbb7a9f-de9f-11f1-b6b1-bc24113d770e:7", "time": "2026-11-12T10:07:00Z", "sql": "insert into d.t values (7)",
	}
	code, out, errOut := runAPI(t, dryAPI, "branch", "fork", "parent", "--at", "2026-11-12T10:07:30Z", "--dry-run")
	if code != 0 || !strings.Contains(out, "Dry run") || !strings.Contains(out, "c1") || !strings.Contains(out, "2 transaction(s)") {
		t.Fatalf("dry-run exit=%d out=%q err=%q", code, out, errOut)
	}
	// --output json dry-run (with optional child name).
	code, out, errOut = runAPI(t, dryAPI, "--output", "json", "branch", "fork", "parent", "child-at", "--at", "2026-11-12T10:07:30Z", "--dry-run")
	if code != 0 || !strings.Contains(out, `"dry_run": true`) {
		t.Fatalf("dry-run json exit=%d out=%q err=%q", code, out, errOut)
	}
	if code, _, _ := runAPI(t, api, "branch", "fork", "parent", "--at", "2026-11-12T10:07:30Z"); code == 0 {
		t.Error("expected error when <new-name> omitted without --dry-run")
	}

	// Mutual exclusion and invalid flag checks.
	for _, args := range [][]string{
		{"branch", "fork", "parent", "child", "--checkpoint", "c1", "--at", "2026-11-12T10:00:00Z"},
		{"branch", "fork", "parent", "child", "--checkpoint", "c1", "--gtid", "u:1"},
		{"branch", "fork", "parent", "child", "--at", "2026-11-12T10:00:00Z", "--gtid", "u:1"},
		{"branch", "fork", "parent", "child", "--before"},
		{"branch", "fork", "parent", "child", "--after"},
		{"branch", "fork", "parent", "child", "--at", "2026-11-12T10:00:00Z", "--before"},
		{"branch", "fork", "parent", "child", "--gtid", "u:1", "--before", "--after"},
		{"branch", "fork", "parent", "child", "--line", "0"},
		{"branch", "fork", "parent", "child", "--dry-run"},
		{"branch", "fork", "parent", "child", "--at", "bad-time"},
		{"branch", "fork", "parent", "child", "--at", ""},
		{"branch", "fork", "parent", "child", "--gtid", ""},
		{"branch", "fork", "parent", "child", "--gtid", "u:1", "--line", "-1"},
	} {
		if code, _, _ := runAPI(t, api, args...); code == 0 {
			t.Errorf("args %v: want non-zero exit", args)
		}
	}
}
