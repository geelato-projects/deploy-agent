package api

import (
	"strings"
	"testing"
)

const uninstallRecipe = `{"executor":"host","host":{"strategy":"process"},"healthcheck":{}}`

func uninstallJob(body string) []byte {
	return []byte(`{"id":"job-0001","attempt":1,"type":"uninstall","app":"demo","agent_id":"agent_1","recipe":` +
		body + `,"exp":253370736000,"signature":"c2ln"}`)
}

func TestDecodeJobAcceptsUninstallJob(t *testing.T) {
	j, err := DecodeJob(uninstallJob(uninstallRecipe))
	if err != nil {
		t.Fatalf("DecodeJob: %v", err)
	}
	if j.App != "demo" || j.Version != "" || j.Artifact.ID != "" {
		t.Fatalf("uninstall job should not require version or artifact: %+v", j)
	}
	// 卸载 recipe 不补默认值：原样字段进入签名
	if j.Recipe.Healthcheck.IntervalSec != 0 || j.Recipe.RetainReleases != 0 {
		t.Fatalf("uninstall validation must not fill defaults: %+v", j.Recipe)
	}
}

func TestDecodeJobRejectsBadUninstallJobs(t *testing.T) {
	bad := map[string]string{
		"unknown strategy": `{"executor":"host","host":{"strategy":"shell"},"healthcheck":{}}`,
		"bad unit":         `{"executor":"host","host":{"strategy":"systemd","unit":"demo.service"},"healthcheck":{}}`,
		"bad executor":     `{"executor":"kubernetes","healthcheck":{}}`,
		"ops payload":      `{"executor":"host","host":{"strategy":"process"},"healthcheck":{},"ops":{"mode":"llm","description":"x"}}`,
	}
	for name, recipe := range bad {
		if _, err := DecodeJob(uninstallJob(recipe)); err == nil {
			t.Errorf("%s: want an error for %s", name, recipe)
		}
	}
	if _, err := DecodeJob([]byte(strings.Replace(string(uninstallJob(uninstallRecipe)), `"app":"demo"`, `"app":"../demo"`, 1))); err == nil {
		t.Error("bad app: want an error")
	}
}

func TestUninstallSigningPayloadUsesRawRecipe(t *testing.T) {
	j, err := DecodeJob(uninstallJob(uninstallRecipe))
	if err != nil {
		t.Fatal(err)
	}
	got := string(j.SigningPayload())
	wantPrefix := "job-0001|1|uninstall|demo||agent_1|||0||"
	if !strings.HasPrefix(got, wantPrefix) {
		t.Fatalf("payload prefix\n got %q\nwant %q", got, wantPrefix)
	}
	// recipe 摘要计入签名，且与原样字段的 marshal 一致
	if !strings.HasSuffix(got, "|253370736000") {
		t.Fatalf("payload %q", got)
	}
}
