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
}
