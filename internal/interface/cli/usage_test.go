package cli_test

import (
	"strings"
	"testing"
	"time"
)

func TestUsageCLI_テーブルとJSONとフィルタフラグで表示する(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	api := newFakeAPI()
	payload := map[string]any{
		"collected_at": now.Format(time.RFC3339),
		"warn_percent": 80,
		"hard_limit":   false,
		"branches": []any{
			map[string]any{
				"name": "b1", "base": "prod", "node": "n1", "owner": "user:alice@example.com", "owner_name": "Alice", "team": "payments",
				"written_bytes": 6 << 30, "snapshots_bytes": 2 << 30, "total_bytes": 8 << 30, "limit_bytes": 10 << 30, "usage_percent": 80.0, "status": "warning",
				"created_at": now.Add(-24 * time.Hour).Format(time.RFC3339), "last_accessed_at": now.Add(-time.Hour).Format(time.RFC3339),
			},
			map[string]any{
				"name": "b2", "base": "prod", "node": "n1", "owner": "token:t1", "owner_name": "", "team": "",
				"written_bytes": 1 << 20, "snapshots_bytes": 0, "total_bytes": 1 << 20, "limit_bytes": 0, "usage_percent": 0, "status": "ok",
			},
		},
		"users": []any{
			map[string]any{
				"user": "user:alice@example.com", "display_name": "Alice", "team": "payments", "branch_count": 1,
				"written_bytes": 6 << 30, "snapshots_bytes": 2 << 30, "total_bytes": 8 << 30, "limit_bytes": 10 << 30, "usage_percent": 80.0, "status": "warning",
			},
			map[string]any{
				"user": "token:t1", "display_name": "", "team": "", "branch_count": 1,
				"written_bytes": 1 << 20, "snapshots_bytes": 0, "total_bytes": 1 << 20, "limit_bytes": 0, "usage_percent": 0, "status": "ok",
			},
		},
		"teams": []any{
			map[string]any{
				"team": "payments", "branch_count": 1,
				"written_bytes": 6 << 30, "snapshots_bytes": 2 << 30, "total_bytes": 8 << 30, "limit_bytes": 20 << 30, "usage_percent": 40.0, "status": "ok",
			},
		},
		"bases": []any{
			map[string]any{
				"name": "prod", "node_count": 1, "written_bytes": 12 << 30, "snapshots_bytes": 0, "total_bytes": 12 << 30,
				"created_at": now.Add(-48 * time.Hour).Format(time.RFC3339),
			},
		},
		"warnings": []any{
			map[string]any{"scope": "branch", "subject": "b1", "status": "warning", "used_bytes": 8 << 30, "limit_bytes": 10 << 30, "usage_percent": 80.0},
		},
		"cleanup_candidates": []any{},
	}
	api.answers["GET /v1/usage?by=branch&sort=size&stale_days=7"] = payload
	api.answers["GET /v1/usage?by=user&sort=size&stale_days=7"] = payload
	api.answers["GET /v1/usage?by=team&sort=size&stale_days=7"] = payload
	api.answers["GET /v1/usage?by=base&sort=size&stale_days=7"] = payload
	api.answers["GET /v1/usage?by=all&order=asc&sort=name&stale_days=14&team=payments&user=alice"] = payload
	api.answers["GET /v1/usage?by=all&sort=size&stale_days=7"] = payload

	code, out, errOut := runAPI(t, api, "usage", "--by", "branch", "--sort", "size")
	if code != 0 {
		t.Fatalf("usage --by branch failed (%d): %s", code, errOut)
	}
	if !strings.Contains(out, "b1") || !strings.Contains(out, "8.0 GiB") || !strings.Contains(out, "warning") {
		t.Fatalf("unexpected branch table:\n%s", out)
	}

	if codeU, outU, errU := runAPI(t, api, "usage", "--by", "user"); codeU != 0 || !strings.Contains(outU, "Alice") {
		t.Fatalf("usage --by user failed (%d): %s", codeU, errU)
	}
	if codeT, outT, errT := runAPI(t, api, "usage", "--by", "team"); codeT != 0 || !strings.Contains(outT, "payments") {
		t.Fatalf("usage --by team failed (%d): %s", codeT, errT)
	}
	if codeB, outB, errB := runAPI(t, api, "usage", "--by", "base"); codeB != 0 || !strings.Contains(outB, "prod") {
		t.Fatalf("usage --by base failed (%d): %s", codeB, errB)
	}
	if codeAll, outAll, errAll := runAPI(t, api, "usage", "--sort", "name", "--asc", "--stale-days", "14", "--user", "alice", "--team", "payments"); codeAll != 0 || !strings.Contains(outAll, "Warnings:") || !strings.Contains(outAll, "prod") {
		t.Fatalf("usage all failed (%d): %s", codeAll, errAll)
	}
	if codeJ, outJ, errJ := runAPI(t, api, "usage", "--json"); codeJ != 0 || !strings.Contains(outJ, `"branches"`) || !strings.Contains(outJ, `"b1"`) {
		t.Fatalf("usage --json failed (%d): %s", codeJ, errJ)
	}
	if codeErr, _, _ := runAPI(t, api, "usage", "--by", "branch", "--sort", "unknown"); codeErr == 0 {
		t.Fatal("unstubbed query path should return non-zero exit code")
	}
}
