package httpapi_test

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/db-branch/db-branch/internal/domain"
	"github.com/db-branch/db-branch/internal/interface/httpapi"
	"github.com/db-branch/db-branch/internal/usecase/dbbranch"
	"github.com/db-branch/db-branch/internal/usecase/operation"
)

type sampleRuntimes struct {
	installed  []domain.RuntimeRef
	available  map[domain.Engine][]domain.RuntimeRef
	listErr    error
	installErr error
	installs   []domain.RuntimeRef
}

func (r *sampleRuntimes) Install(_ context.Context, ref domain.RuntimeRef) error {
	if r.installErr != nil {
		return r.installErr
	}
	for _, cur := range r.installed {
		if cur == ref {
			return domain.ErrRuntimeInstalled
		}
	}
	r.installs = append(r.installs, ref)
	r.installed = append(r.installed, ref)
	return nil
}

func (r *sampleRuntimes) Remove(context.Context, domain.RuntimeRef) error { return nil }

func (r *sampleRuntimes) List(context.Context) ([]domain.RuntimeRef, error) {
	if r.listErr != nil {
		return nil, r.listErr
	}
	return append([]domain.RuntimeRef(nil), r.installed...), nil
}

func (r *sampleRuntimes) Available(e domain.Engine) []domain.RuntimeRef {
	return append([]domain.RuntimeRef(nil), r.available[e]...)
}

func TestSampleBase_既定のMySQLサンプルを作成し既にあるランタイムを再利用する(t *testing.T) {
	f := newFixture(t)
	var dumpSaw string
	origCreate := f.branches
	_ = origCreate
	rt := &sampleRuntimes{
		installed: []domain.RuntimeRef{
			{Engine: domain.MySQL, Version: "5.7.44"},
			{Engine: domain.MySQL, Version: "8.0.43"},
			{Engine: domain.MySQL, Version: "8.4.13"},
		},
		available: map[domain.Engine][]domain.RuntimeRef{
			domain.MySQL: {
				{Engine: domain.MySQL, Version: "9.6.0"},
				{Engine: domain.MySQL, Version: "8.4.13"},
				{Engine: domain.MySQL, Version: "8.0.46"},
			},
		},
	}
	f.srv.Runtimes = rt

	// Wrap Branches so we can inspect the temporary SQL file passed to CreateBase.
	f.srv.Branches = func() (httpapi.Branches, error) {
		return &sampleInspectBranches{fakeBranches: f.branches, onCreate: func(dump string) {
			b, err := os.ReadFile(dump)
			if err == nil {
				dumpSaw = string(b)
			}
		}}, nil
	}

	resp, body := f.do(t, "POST", "/v1/bases/sample", map[string]any{})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d, body = %v", resp.StatusCode, body)
	}
	if body["kind"] != "base.create" {
		t.Errorf("kind = %v, want base.create", body["kind"])
	}
	op := f.waitOp(t, body["id"].(string))
	if op.State != operation.Succeeded {
		t.Fatalf("op state = %s, err = %q", op.State, op.Error)
	}
	if len(rt.installs) != 0 {
		t.Errorf("expected no runtime install when 8.0.43 is already installed, got %v", rt.installs)
	}
	b, ok := f.branches.bases["shop"]
	if !ok {
		t.Fatal("shop base was not created")
	}
	if b.Runtime.String() != "mysql@8.0.43" {
		t.Errorf("runtime = %s, want mysql@8.0.43", b.Runtime)
	}
	if b.Description != domain.SampleBaseDescription {
		t.Errorf("description = %q", b.Description)
	}
	if !strings.Contains(dumpSaw, "CREATE DATABASE IF NOT EXISTS shop") {
		t.Errorf("dump did not contain shop SQL: %q", dumpSaw)
	}
}

func TestSampleBase_ランタイム未導入時はカタログ既定版を入れてから作成する(t *testing.T) {
	f := newFixture(t)
	rt := &sampleRuntimes{
		installed: []domain.RuntimeRef{
			{Engine: domain.MySQL, Version: "5.7.44"}, // 5.x is unsuitable for WITH RECURSIVE
			{Engine: domain.MySQL, Version: "8.4.13"}, // 8.4 is installed, but default sample wants 8.0
			{Engine: domain.Postgres, Version: "19.0"}, // 19 is installed, but default sample wants 18
		},
		available: map[domain.Engine][]domain.RuntimeRef{
			domain.MySQL: {
				{Engine: domain.MySQL, Version: "9.6.0"},
				{Engine: domain.MySQL, Version: "8.4.13"},
				{Engine: domain.MySQL, Version: "8.0.46"},
			},
			domain.Postgres: {
				{Engine: domain.Postgres, Version: "19.0"},
				{Engine: domain.Postgres, Version: "18.7"},
			},
		},
	}
	f.srv.Runtimes = rt

	// Cluster mode records AddRuntime too.
	cl := &fakeCluster{status: httpapi.ClusterStatus{Mode: "cluster", Leader: "node1", Nodes: []httpapi.NodeStatus{{Name: "node1"}, {Name: "node2"}}}}
	f.srv.Cluster = cl

	var dumpSaw string
	f.srv.Branches = func() (httpapi.Branches, error) {
		return &sampleInspectBranches{fakeBranches: f.branches, onCreate: func(dump string) {
			b, _ := os.ReadFile(dump)
			dumpSaw = string(b)
		}}, nil
	}

	resp, body := f.do(t, "POST", "/v1/bases/sample", map[string]any{"engine": "postgres", "name": "pgshop"})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("postgres status = %d, body = %v", resp.StatusCode, body)
	}
	op := f.waitOp(t, body["id"].(string))
	if op.State != operation.Succeeded {
		t.Fatalf("postgres op state = %s, err = %q", op.State, op.Error)
	}
	if len(rt.installs) != 1 || rt.installs[0].String() != "postgres@18.7" {
		t.Errorf("installed = %v, want [postgres@18.7]", rt.installs)
	}
	if len(cl.added) != 1 || cl.added[0] != "postgres@18.7" {
		t.Errorf("cluster AddRuntime = %v, want [postgres@18.7]", cl.added)
	}
	if !strings.Contains(dumpSaw, "generate_series") {
		t.Errorf("postgres dump missing generate_series")
	}

	// MySQL with 5.7 and 8.4 installed still installs 8.0.46.
	resp, body = f.do(t, "POST", "/v1/bases/sample", map[string]any{"engine": "mysql"})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("mysql status = %d, body = %v", resp.StatusCode, body)
	}
	op = f.waitOp(t, body["id"].(string))
	if op.State != operation.Succeeded {
		t.Fatalf("mysql op state = %s, err = %q", op.State, op.Error)
	}
	if f.branches.bases["shop"].Runtime.String() != "mysql@8.0.46" {
		t.Errorf("mysql runtime = %s, want mysql@8.0.46", f.branches.bases["shop"].Runtime)
	}
}

func TestSampleBase_runtime指定で任意の適格版を使え不正指定は400で拒否する(t *testing.T) {
	f := newFixture(t)
	rt := &sampleRuntimes{
		installed: []domain.RuntimeRef{{Engine: domain.MySQL, Version: "8.4.13"}},
		available: map[domain.Engine][]domain.RuntimeRef{
			domain.MySQL: {
				{Engine: domain.MySQL, Version: "8.4.13"},
				{Engine: domain.MySQL, Version: "8.0.46"},
			},
			domain.MariaDB: {
				{Engine: domain.MariaDB, Version: "11.4.14"},
			},
			domain.Postgres: {
				{Engine: domain.Postgres, Version: "19.0"},
				{Engine: domain.Postgres, Version: "18.7"},
			},
		},
	}
	f.srv.Runtimes = rt

	// Explicit mysql@8.4.13 reuses installed runtime.
	resp, body := f.do(t, "POST", "/v1/bases/sample", map[string]any{"engine": "mysql", "runtime": "mysql@8.4.13"})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("explicit mysql status = %d, body = %v", resp.StatusCode, body)
	}
	op := f.waitOp(t, body["id"].(string))
	if op.State != operation.Succeeded {
		t.Fatalf("explicit mysql op = %s (%s)", op.State, op.Error)
	}
	if f.branches.bases["shop"].Runtime.String() != "mysql@8.4.13" || len(rt.installs) != 0 {
		t.Errorf("runtime = %s, installs = %v, want mysql@8.4.13 and no installs", f.branches.bases["shop"].Runtime, rt.installs)
	}

	// Omitting engine infers it from runtime.
	resp, body = f.do(t, "POST", "/v1/bases/sample", map[string]any{"runtime": "postgres@19.0", "name": "pg19"})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("explicit pg19 status = %d, body = %v", resp.StatusCode, body)
	}
	op = f.waitOp(t, body["id"].(string))
	if op.State != operation.Succeeded {
		t.Fatalf("explicit pg19 op = %s (%s)", op.State, op.Error)
	}
	if f.branches.bases["pg19"].Runtime.String() != "postgres@19.0" {
		t.Errorf("pg19 runtime = %s, want postgres@19.0", f.branches.bases["pg19"].Runtime)
	}

	// Default MariaDB picks 11.4 series.
	resp, body = f.do(t, "POST", "/v1/bases/sample", map[string]any{"engine": "mariadb", "name": "mshop"})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("mariadb sample status = %d, body = %v", resp.StatusCode, body)
	}
	op = f.waitOp(t, body["id"].(string))
	if op.State != operation.Succeeded {
		t.Fatalf("mariadb sample op = %s (%s)", op.State, op.Error)
	}
	if f.branches.bases["mshop"].Runtime.String() != "mariadb@11.4.14" {
		t.Errorf("mshop runtime = %s, want mariadb@11.4.14", f.branches.bases["mshop"].Runtime)
	}

	// Invalid / mismatched / unsuitable runtime -> 400.
	badCases := []map[string]any{
		{"engine": "mysql", "runtime": "postgres@18.7"},
		{"engine": "mysql", "runtime": "mysql@5.7.44"},
		{"runtime": "mysql@5.7.44"},
		{"runtime": "mysql@latest"},
		{"engine": "oracle", "runtime": "mysql@8.4.13"},
	}
	for _, req := range badCases {
		resp, _ := f.do(t, "POST", "/v1/bases/sample", req)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("req %v status = %d, want 400", req, resp.StatusCode)
		}
	}

	// Unknown version not installed and not in catalog -> 422.
	resp, _ = f.do(t, "POST", "/v1/bases/sample", map[string]any{"runtime": "mysql@8.0.99", "name": "shop2"})
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("missing runtime status = %d, want 422", resp.StatusCode)
	}
}

func TestSampleBase_同名Baseが存在すると409で不正値や未対応エンジンを拒否する(t *testing.T) {
	f := newFixture(t)
	rt := &sampleRuntimes{
		installed: []domain.RuntimeRef{{Engine: domain.MySQL, Version: "8.4.13"}},
	}
	f.srv.Runtimes = rt

	// Duplicate name ("prod" already exists in fixture) -> 409 already_exists.
	resp, body := f.do(t, "POST", "/v1/bases/sample", map[string]any{"name": "prod"})
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("dup status = %d, body = %v, want 409", resp.StatusCode, body)
	}

	// Invalid name -> 400.
	resp, _ = f.do(t, "POST", "/v1/bases/sample", map[string]any{"name": "Bad Name"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("bad name status = %d, want 400", resp.StatusCode)
	}

	// Unknown engine -> 400.
	resp, _ = f.do(t, "POST", "/v1/bases/sample", map[string]any{"engine": "oracle"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("unknown engine status = %d, want 400", resp.StatusCode)
	}

	// No runtime available in catalog -> 422 runtime_unavailable.
	resp, _ = f.do(t, "POST", "/v1/bases/sample", map[string]any{"engine": "postgres"})
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("no catalog runtime status = %d, want 422", resp.StatusCode)
	}

	// Runtimes install failure fails operation without polluting cluster runtimes.
	rt.installed = nil
	rt.available = map[domain.Engine][]domain.RuntimeRef{
		domain.MySQL: {{Engine: domain.MySQL, Version: "8.4.13"}},
	}
	rt.installErr = errors.New("network down")
	clFail := &fakeCluster{status: httpapi.ClusterStatus{Mode: "cluster", Leader: "node1"}}
	f.srv.Cluster = clFail
	resp, body = f.do(t, "POST", "/v1/bases/sample", map[string]any{})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 before install failure, got %d", resp.StatusCode)
	}
	op := f.waitOp(t, body["id"].(string))
	if op.State != operation.Failed {
		t.Errorf("op state = %s, want failed", op.State)
	}
	if len(clFail.added) != 0 {
		t.Errorf("failed install must not call Cluster.AddRuntime, got %v", clFail.added)
	}

	// Mixed cluster (< ProtocolMariaDB) refuses MariaDB sample base (by engine or runtime) with 503 cluster_upgrading before installing.
	rt.installErr = nil
	rt.available[domain.MariaDB] = []domain.RuntimeRef{{Engine: domain.MariaDB, Version: "11.4.14"}}
	clMixed := &fakeCluster{status: httpapi.ClusterStatus{Mode: "cluster", Leader: "node1", Protocol: domain.ProtocolRuntimeArtifacts}}
	f.srv.Cluster = clMixed
	for _, payload := range []map[string]any{
		{"engine": "mariadb", "name": "mdbshop"},
		{"runtime": "mariadb@11.4.14", "name": "mdbshop2"},
	} {
		resp, body = f.do(t, "POST", "/v1/bases/sample", payload)
		if resp.StatusCode != http.StatusServiceUnavailable || errCode(body) != "cluster_upgrading" {
			t.Fatalf("mixed cluster MariaDB sample (%v) = %d %v, want 503 cluster_upgrading", payload, resp.StatusCode, body)
		}
	}
	if len(rt.installs) != 0 || len(clMixed.added) != 0 {
		t.Errorf("mixed cluster MariaDB sample had side effects: installs=%v added=%v", rt.installs, clMixed.added)
	}
}

type sampleInspectBranches struct {
	*fakeBranches
	onCreate func(dump string)
}

func (b *sampleInspectBranches) CreateBase(ctx context.Context, r dbbranch.CreateBaseRequest, rep dbbranch.Reporter) (domain.Base, error) {
	if b.onCreate != nil {
		b.onCreate(r.Dump)
	}
	return b.fakeBranches.CreateBase(ctx, r, rep)
}
