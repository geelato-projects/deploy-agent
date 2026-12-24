package api

import (
	"strings"
	"testing"
)

func TestDecodeOpsJob(t *testing.T) {
	body := `{"id":"job-1","attempt":1,"type":"ops","agent_id":"agent_1",
		"ops":{"mode":"tool","tool":"disk_usage_check","params":{"path":"/tmp","top":5}},
		"exp":4102444800,"signature":"c2ln"}`
	j, err := DecodeJob([]byte(body))
	if err != nil {
		t.Fatalf("DecodeJob: %v", err)
	}
	if j.Type != TypeOps || j.Ops == nil || j.Ops.Mode != OpsModeTool || j.Ops.Tool != "disk_usage_check" {
		t.Fatalf("decoded: %+v", j)
	}
	base := string(j.SigningPayload())
	if !strings.HasPrefix(base, "job-1|1|ops|agent_1|") {
		t.Fatalf("signing payload: %s", base)
	}
	changed := *j
	ops := *j.Ops
	ops.Params = map[string]any{"path": "/etc", "top": 5}
	changed.Ops = &ops
	if string(changed.SigningPayload()) == base {
		t.Fatal("signing payload must cover ops params")
	}
}

func TestDecodeOpsJobRejectsBadShapes(t *testing.T) {
	base := `{"id":"job-1","attempt":1,"type":"ops","agent_id":"agent_1","ops":%s,"exp":4102444800,"signature":"c2ln"}`
	cases := []string{
		`{"mode":"llm"}`,
		`{"mode":"tool"}`,
		`{"mode":"llm","description":"x","tool":"disk_usage_check"}`,
		`{"mode":"tool","tool":"disk_usage_check","description":"x"}`,
		`{"mode":"tool","tool":"bad/tool"}`,
		`{"mode":"nope","description":"x"}`,
	}
	for _, ops := range cases {
		body := strings.Replace(base, "%s", ops, 1)
		if _, err := DecodeJob([]byte(body)); err == nil {
			t.Errorf("ops=%s: want error", ops)
		}
	}
	if _, err := DecodeJob([]byte(`{"id":"job-1","attempt":1,"type":"deploy","app":"a","version":"1.0.0","agent_id":"agent_1","artifact":{"id":"x","sha256":"` + strings.Repeat("a", 64) + `","download_url":"https://panel.example/d"},"recipe":{"executor":"host","host":{"strategy":"process"},"healthcheck":{"type":"http","port":80}},"ops":{"mode":"llm","description":"x"},"exp":4102444800,"signature":"c2ln"}`)); err == nil {
		t.Fatal("deploy job with ops payload must be rejected")
	}
}
