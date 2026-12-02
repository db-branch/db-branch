package cli_test

import (
	"strings"
	"testing"
)

func TestBaseCreateSample_既定値とオプションでサンプルBase作成APIを呼ぶ(t *testing.T) {
	api := newFakeAPI()
	api.answers["POST /v1/bases/sample"] = accepted("op_1", "base.create")
	api.opStates = []map[string]any{{"id": "op_1", "state": "succeeded"}}

	if code, _, errOut := runAPI(t, api, "base", "create-sample"); code != 0 {
		t.Fatalf("default create-sample exit %d: %s", code, errOut)
	}
	body := api.bodies["POST /v1/bases/sample"].(map[string]any)
	if body["engine"] != "mysql" || body["name"] != "shop" {
		t.Errorf("default body = %v, want engine=mysql name=shop", body)
	}

	if code, out, errOut := runAPI(t, api, "base", "create-sample", "--engine", "postgres", "--name", "pgshop", "--node", "n2", "--replicas", "origin", "--no-wait"); code != 0 {
		t.Fatalf("postgres create-sample exit %d: %s", code, errOut)
	} else if !strings.Contains(out, "op_1") {
		t.Errorf("no-wait output = %q, want op_1", out)
	}
	body = api.bodies["POST /v1/bases/sample"].(map[string]any)
	if body["engine"] != "postgres" || body["name"] != "pgshop" || body["node"] != "n2" {
		t.Errorf("postgres body = %v", body)
	}
	if _, hasReplicas := body["replica_nodes"]; !hasReplicas {
		t.Errorf("expected replica_nodes in body: %v", body)
	}

	if code, _, _ := runAPI(t, api, "base", "create-sample", "--name", "Bad Name"); code == 0 {
		t.Error("invalid --name should fail")
	}
	if code, _, _ := runAPI(t, api, "base", "create-sample", "--replicas", "a,,b"); code == 0 {
		t.Error("invalid --replicas should fail")
	}

	if code, _, errOut := runAPI(t, api, "base", "create-sample", "--runtime", "postgres@19.0"); code != 0 {
		t.Fatalf("create-sample --runtime postgres@19.0 exit %d: %s", code, errOut)
	}
	body = api.bodies["POST /v1/bases/sample"].(map[string]any)
	if body["runtime"] != "postgres@19.0" {
		t.Errorf("runtime = %v, want postgres@19.0", body["runtime"])
	}
	if _, hasEngine := body["engine"]; hasEngine {
		t.Errorf("engine should be omitted when --engine is not set alongside --runtime, got %v", body["engine"])
	}

	if code, _, errOut := runAPI(t, api, "base", "create-sample", "--engine", "mysql", "--runtime", "mysql@8.4.13"); code != 0 {
		t.Fatalf("create-sample --engine mysql --runtime mysql@8.4.13 exit %d: %s", code, errOut)
	}
	body = api.bodies["POST /v1/bases/sample"].(map[string]any)
	if body["engine"] != "mysql" || body["runtime"] != "mysql@8.4.13" {
		t.Errorf("explicit body = %v, want engine=mysql runtime=mysql@8.4.13", body)
	}

	if code, _, errOut := runAPI(t, api, "base", "create-sample", "--engine", "mariadb"); code != 0 {
		t.Fatalf("create-sample --engine mariadb exit %d: %s", code, errOut)
	}
	body = api.bodies["POST /v1/bases/sample"].(map[string]any)
	if body["engine"] != "mariadb" {
		t.Errorf("mariadb body = %v, want engine=mariadb", body)
	}
}
