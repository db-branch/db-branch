package httpapi_test

import (
	"context"
	"strings"
	"testing"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/interface/httpapi"
	"github.com/db-branch/db-branch/internal/usecase/settings"
	"github.com/db-branch/db-branch/pkg/ext"
)

func TestConfigOverrideAPI_ベース設定の取得と更新とバリデーションと認可と監査(t *testing.T) {
	f := newFixture(t)
	sink := &recordingSink{}
	f.srv.Ext = ext.Module{AuditSink: sink}
	f.srv.TokenAuth = &fakeTokens{}
	f.branches.bases["prod"] = domain.Base{Name: name("prod"), Runtime: mysql84, Status: domain.BaseReady}
	f.branches.bases["ch"] = domain.Base{Name: name("ch"), Runtime: domain.RuntimeRef{Engine: domain.Engine("clickhouse"), Version: "26.1"}, Status: domain.BaseReady}
	f.branches.engineConfigs = map[domain.Engine]string{domain.MySQL: "max_connections=200\n"}
	f.branches.baseWarnings = map[string][]string{"prod": {"module overrides log_bin"}}

	// Missing config_override field -> 400.
	resp, body := f.do(t, "PUT", "/v1/bases/prod/config", map[string]any{})
	if resp.StatusCode != 400 || errCode(body) != "invalid_request" {
		t.Fatalf("missing field: %d %v", resp.StatusCode, body)
	}

	// Forbidden key -> 400.
	resp, body = f.do(t, "PUT", "/v1/bases/prod/config", map[string]any{"config_override": "datadir=/tmp"})
	if resp.StatusCode != 400 || errCode(body) != "invalid_request" {
		t.Fatalf("forbidden key: %d %v", resp.StatusCode, body)
	}

	// Valid PUT -> 200 with notice, warnings, effective entries.
	resp, body = f.do(t, "PUT", "/v1/bases/prod/config", map[string]any{"config_override": "max_connections=400\n"})
	if resp.StatusCode != 200 {
		t.Fatalf("valid PUT: %d %v", resp.StatusCode, body)
	}
	if notice, _ := body["notice"].(string); !strings.Contains(notice, "next server start") {
		t.Errorf("notice = %q", notice)
	}
	if eff, _ := body["effective"].([]any); len(eff) != 1 {
		t.Errorf("effective = %v", body["effective"])
	}
	if warns, _ := body["warnings"].([]any); len(warns) != 1 {
		t.Errorf("warnings = %v", body["warnings"])
	}
	if !strings.Contains(strings.Join(sink.actions(), " "), "base.config:local:base/prod:ok") {
		t.Errorf("audit missing base.config: %v", sink.actions())
	}

	// GET /v1/bases/prod/config returns base_override and engine_override.
	resp, body = f.do(t, "GET", "/v1/bases/prod/config", nil)
	if resp.StatusCode != 200 || body["base_override"] != "max_connections=400\n" || body["engine_override"] != "max_connections=200\n" {
		t.Fatalf("GET base config: %d %v", resp.StatusCode, body)
	}

	// branches-scoped token is forbidden for base.config.read and base.config.
	h := f.srv.Handler(false)
	for _, method := range []string{"GET", "PUT"} {
		r, _ := send(t, h, method, "/v1/bases/prod/config", map[string]any{"config_override": ""}, bearer("t-branches"))
		if r.StatusCode != 403 {
			t.Errorf("%s /v1/bases/prod/config with branches token = %d, want 403", method, r.StatusCode)
		}
	}

	// Unsupported engine -> 409, missing base -> 404.
	resp, _ = f.do(t, "GET", "/v1/bases/ch/config", nil)
	if resp.StatusCode != 409 {
		t.Errorf("unsupported base GET: %d", resp.StatusCode)
	}
	resp, _ = f.do(t, "GET", "/v1/bases/nope/config", nil)
	if resp.StatusCode != 404 {
		t.Errorf("missing base GET: %d", resp.StatusCode)
	}

	// Mixed cluster protocol (< 39) blocks PUT /v1/bases/{name}/config with 503.
	f.srv.Cluster = &fakeClusterStatus{proto: domain.ProtocolMCPOAuth}
	resp, body = f.do(t, "PUT", "/v1/bases/prod/config", map[string]any{"config_override": ""})
	if resp.StatusCode != 503 || errCode(body) != "cluster_upgrading" {
		t.Fatalf("mixed cluster: %d %v", resp.StatusCode, body)
	}
}

func TestConfigOverrideAPI_ブランチ設定確認とSettings経由のエンジン既定更新(t *testing.T) {
	f := newFixture(t)
	f.srv.TokenAuth = &fakeTokens{}
	f.branches.bases["prod"] = domain.Base{Name: name("prod"), Runtime: mysql84, Status: domain.BaseReady, ConfigOverride: "max_connections=400\n"}
	f.branches.branches["feat"] = domain.Branch{Name: name("feat"), Base: name("prod"), Runtime: mysql84, Status: domain.BranchReady, Access: domain.AccessOpen}
	f.branches.engineConfigs = map[domain.Engine]string{domain.MySQL: "binlog_row_image=MINIMAL\n"}
	f.branches.branchExtra = map[string][]string{"feat": {"binlog_row_image=FULL"}}

	// GET /v1/branches/feat/config works even for branches-scoped token.
	resp, body := send(t, f.srv.Handler(false), "GET", "/v1/branches/feat/config", nil, bearer("t-branches"))
	if resp.StatusCode != 200 {
		t.Fatalf("GET branch config: %d %v", resp.StatusCode, body)
	}
	if warns, _ := body["warnings"].([]any); len(warns) != 1 {
		t.Errorf("expected module collision warning, got %v", body["warnings"])
	}

	// GET /v1/branches/feat includes config_warnings.
	resp, body = f.do(t, "GET", "/v1/branches/feat", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GET branch: %d %v", resp.StatusCode, body)
	}
	if warns, _ := body["config_warnings"].([]any); len(warns) != 1 {
		t.Errorf("expected config_warnings on branch JSON, got %v", body["config_warnings"])
	}

	// PUT /v1/settings/core with config.mysql returns notice and warnings.
	f.srv.Settings = &settings.Service{
		Store: &memSettingsStore{m: map[string]map[string]string{}},
		Core: []ext.Setting{
			{Key: "config.mysql", Label: "MySQL config override", Type: "text"},
			{Key: "config.mariadb", Label: "MariaDB config override", Type: "text"},
			{Key: "config.postgres", Label: "PostgreSQL config override", Type: "text"},
		},
		Checks: map[string]func(string) error{
			"config.mysql": func(v string) error { return domain.ValidateConfigOverride(domain.MySQL, v) },
		},
	}
	f.branches.engineWarnings = map[domain.Engine][]string{domain.MySQL: {"runtime mysql@8.0.46 note"}}
	resp, body = f.do(t, "PUT", "/v1/settings/core", map[string]any{"values": map[string]string{"config.mysql": "max_connections=300"}})
	if resp.StatusCode != 200 {
		t.Fatalf("PUT settings/core: %d %v", resp.StatusCode, body)
	}
	if notice, _ := body["notice"].(string); !strings.Contains(notice, "next server start") {
		t.Errorf("settings PUT notice = %q", notice)
	}
	if warns, _ := body["warnings"].([]any); len(warns) != 1 {
		t.Errorf("settings PUT warnings = %v", body["warnings"])
	}
}

type fakeClusterStatus struct {
	httpapi.Cluster
	proto int
}

func (c *fakeClusterStatus) Status(_ context.Context) (httpapi.ClusterStatus, error) {
	return httpapi.ClusterStatus{Protocol: c.proto}, nil
}

type memSettingsStore struct {
	m map[string]map[string]string
}

func (s *memSettingsStore) GetSettings(_ context.Context, scope string) (map[string]string, error) {
	out := map[string]string{}
	for k, v := range s.m[scope] {
		out[k] = v
	}
	return out, nil
}

func (s *memSettingsStore) PutSettings(_ context.Context, scope string, values map[string]string) error {
	cp := map[string]string{}
	for k, v := range values {
		cp[k] = v
	}
	s.m[scope] = cp
	return nil
}
