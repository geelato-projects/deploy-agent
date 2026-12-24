package api

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

const minRecipe = `{"executor":"host","host":{"strategy":"process"},"healthcheck":{"type":"http","port":8080}}`

func TestDecodeRecipeFillsDefaults(t *testing.T) {
	r, err := DecodeRecipe([]byte(minRecipe))
	if err != nil {
		t.Fatalf("DecodeRecipe: %v", err)
	}
	want := Recipe{
		Executor:       ExecutorHost,
		Host:           HostConfig{Strategy: StrategyProcess, Jar: "app.jar"},
		Healthcheck:    Healthcheck{Type: HealthHTTP, Port: 8080, Path: "/actuator/health", IntervalSec: 5, Retries: 12},
		Precheck:       Precheck{MinFreeDiskMB: 1024},
		RetainReleases: 5,
	}
	if !reflect.DeepEqual(*r, want) {
		t.Fatalf("defaults\ngot  %+v\nwant %+v", *r, want)
	}
}

func TestDecodeRecipeAcceptsEveryShape(t *testing.T) {
	ok := map[string]string{
		"systemd": `{"executor":"host","host":{"strategy":"systemd","unit":"geelato-app@demo"},"healthcheck":{"type":"systemd"}}`,
		"docker":  `{"executor":"docker","docker":{"compose_file":"compose.yaml"},"healthcheck":{"type":"tcp","port":8080}}`,
		"env": `{"executor":"host","host":{"strategy":"process","jar":"custom.jar"},"healthcheck":{"type":"http","port":1,"path":"/health"},` +
			`"env_files":["` + filepath.ToSlash(os.TempDir()) + `/demo.env"],"retain_releases":1}`,
	}
	for name, body := range ok {
		if _, err := DecodeRecipe([]byte(body)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestDecodeRecipeRejectsUnknownFields(t *testing.T) {
	bad := map[string]string{
		"top level":      `{"executor":"host","host":{"strategy":"process"},"healthcheck":{"type":"http","port":8080},"command":"rm -rf /"}`,
		"nested in host": `{"executor":"host","host":{"strategy":"process","user":"root"},"healthcheck":{"type":"http","port":8080}}`,
		"typo":           `{"executor":"host","host":{"strategy":"process"},"healthcheck":{"type":"http","port":8080},"retain_release":3}`,
	}
	for name, body := range bad {
		if _, err := DecodeRecipe([]byte(body)); err == nil {
			t.Errorf("%s: want an error for %s", name, body)
		}
	}
}

func TestDecodeRecipeRejectsInvalidValues(t *testing.T) {
	bad := map[string]string{
		"unknown executor":  `{"executor":"kubernetes","healthcheck":{"type":"http","port":8080}}`,
		"unknown strategy":  `{"executor":"host","host":{"strategy":"shell"},"healthcheck":{"type":"http","port":8080}}`,
		"missing strategy":  `{"executor":"host","healthcheck":{"type":"http","port":8080}}`,
		"unit without @":    `{"executor":"host","host":{"strategy":"systemd","unit":"demo.service"},"healthcheck":{"type":"http","port":8080}}`,
		"unit wrong prefix": `{"executor":"host","host":{"strategy":"systemd","unit":"nginx@demo"},"healthcheck":{"type":"http","port":8080}}`,
		"unit uppercase":    `{"executor":"host","host":{"strategy":"systemd","unit":"geelato-app@Demo"},"healthcheck":{"type":"http","port":8080}}`,
		"unit with option":  `{"executor":"host","host":{"strategy":"systemd","unit":"geelato-app@demo --now"},"healthcheck":{"type":"http","port":8080}}`,
		"jar with path":     `{"executor":"host","host":{"strategy":"process","jar":"../app.jar"},"healthcheck":{"type":"http","port":8080}}`,
		"jar with slash":    `{"executor":"host","host":{"strategy":"process","jar":"lib/app.jar"},"healthcheck":{"type":"http","port":8080}}`,
		"jar with option":   `{"executor":"host","host":{"strategy":"process","jar":"-h"},"healthcheck":{"type":"http","port":8080}}`,
		"compose with path": `{"executor":"docker","docker":{"compose_file":"../../compose.yaml"},"healthcheck":{"type":"http","port":8080}}`,
		"unknown check":     `{"executor":"host","host":{"strategy":"process"},"healthcheck":{"type":"script","port":8080}}`,
		"port zero":         `{"executor":"host","host":{"strategy":"process"},"healthcheck":{"type":"http","port":0}}`,
		"port too large":    `{"executor":"host","host":{"strategy":"process"},"healthcheck":{"type":"tcp","port":70000}}`,
		"path relative":     `{"executor":"host","host":{"strategy":"process"},"healthcheck":{"type":"http","port":8080,"path":"health"}}`,
		"interval negative": `{"executor":"host","host":{"strategy":"process"},"healthcheck":{"type":"http","port":8080,"interval_sec":-1}}`,
		"interval too long": `{"executor":"host","host":{"strategy":"process"},"healthcheck":{"type":"http","port":8080,"interval_sec":61}}`,
		"retries negative":  `{"executor":"host","host":{"strategy":"process"},"healthcheck":{"type":"http","port":8080,"retries":-3}}`,
		"env file relative": `{"executor":"host","host":{"strategy":"process"},"healthcheck":{"type":"http","port":8080},"env_files":["demo.env"]}`,
		"env file with ..":  `{"executor":"host","host":{"strategy":"process"},"healthcheck":{"type":"http","port":8080},"env_files":["/etc/../demo.env"]}`,
		"disk negative":     `{"executor":"host","host":{"strategy":"process"},"healthcheck":{"type":"http","port":8080},"precheck":{"min_free_disk_mb":-1}}`,
		"retain negative":   `{"executor":"host","host":{"strategy":"process"},"healthcheck":{"type":"http","port":8080},"retain_releases":-5}`,
		"retain too many":   `{"executor":"host","host":{"strategy":"process"},"healthcheck":{"type":"http","port":8080},"retain_releases":51}`,
		"not json":          `executor: host`,
	}
	for name, body := range bad {
		if _, err := DecodeRecipe([]byte(body)); err == nil {
			t.Errorf("%s: want an error for %s", name, body)
		}
	}
}

func TestProcessRuntimeRecipes(t *testing.T) {
	// 旧 Java recipe 的 canonical JSON 不能因新增字段发生变化
	legacy, err := DecodeRecipe([]byte(minRecipe))
	if err != nil {
		t.Fatalf("legacy recipe: %v", err)
	}
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"runtime"`) || strings.Contains(string(raw), `"entry"`) {
		t.Fatalf("legacy recipe gained new fields: %s", raw)
	}
	if legacy.Host.EffectiveRuntime() != RuntimeJava {
		t.Fatalf("default runtime = %q", legacy.Host.EffectiveRuntime())
	}

	node, err := DecodeRecipe([]byte(`{"executor":"host","host":{"strategy":"process","jar":"","runtime":"node","entry":"server.js"},"healthcheck":{"type":"http","port":8080}}`))
	if err != nil {
		t.Fatalf("node recipe: %v", err)
	}
	if node.Host.Runtime != RuntimeNode || node.Host.Entry != "server.js" || node.Host.Jar != "" {
		t.Fatalf("node host: %+v", node.Host)
	}
	goRecipe, err := DecodeRecipe([]byte(`{"executor":"host","host":{"strategy":"process","jar":"","runtime":"go","entry":"app"},"healthcheck":{"type":"tcp","port":8080}}`))
	if err != nil || goRecipe.Host.EffectiveRuntime() != RuntimeGo || goRecipe.Host.Entry != "app" {
		t.Fatalf("go recipe: %+v err=%v", goRecipe, err)
	}

	bad := map[string]string{
		"unknown runtime":      `{"executor":"host","host":{"strategy":"process","runtime":"python","entry":"main.py"},"healthcheck":{"type":"http","port":8080}}`,
		"node without entry":   `{"executor":"host","host":{"strategy":"process","runtime":"node"},"healthcheck":{"type":"http","port":8080}}`,
		"node with jar":        `{"executor":"host","host":{"strategy":"process","runtime":"node","jar":"app.jar","entry":"server.js"},"healthcheck":{"type":"http","port":8080}}`,
		"node entry with path": `{"executor":"host","host":{"strategy":"process","runtime":"node","entry":"lib/server.js"},"healthcheck":{"type":"http","port":8080}}`,
		"java with entry":      `{"executor":"host","host":{"strategy":"process","entry":"server.js"},"healthcheck":{"type":"http","port":8080}}`,
		"systemd with runtime": `{"executor":"host","host":{"strategy":"systemd","unit":"geelato-app@demo","runtime":"node"},"healthcheck":{"type":"systemd"}}`,
	}
	for name, body := range bad {
		if _, err := DecodeRecipe([]byte(body)); err == nil {
			t.Errorf("%s: want error for %s", name, body)
		}
	}
}

func TestRecipeEnvValidationAndCanonicalJSON(t *testing.T) {
	r, err := DecodeRecipe([]byte(`{"executor":"host","host":{"strategy":"process"},"env":{"Z":"last","A":"first"},"healthcheck":{"type":"http","port":8080}}`))
	if err != nil {
		t.Fatalf("process env: %v", err)
	}
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"docker":{"compose_file":""},"env":{"A":"first","Z":"last"},"healthcheck"`) {
		t.Fatalf("env canonical json: %s", raw)
	}

	docker, err := DecodeRecipe([]byte(`{"executor":"docker","docker":{"compose_file":"compose.yaml"},"env":{"APP_ENV":"prod"},"healthcheck":{"type":"tcp","port":8080}}`))
	if err != nil || docker.Env["APP_ENV"] != "prod" {
		t.Fatalf("docker env: %+v err=%v", docker, err)
	}

	bad := map[string]string{
		"systemd env":   `{"executor":"host","host":{"strategy":"systemd","unit":"geelato-app@demo"},"env":{"A":"1"},"healthcheck":{"type":"systemd"}}`,
		"bad key":       `{"executor":"host","host":{"strategy":"process"},"env":{"1BAD":"x"},"healthcheck":{"type":"http","port":8080}}`,
		"key with dash": `{"executor":"host","host":{"strategy":"process"},"env":{"BAD-KEY":"x"},"healthcheck":{"type":"http","port":8080}}`,
		"nul value":     `{"executor":"host","host":{"strategy":"process"},"env":{"A":"a\u0000b"},"healthcheck":{"type":"http","port":8080}}`,
		"number value":  `{"executor":"host","host":{"strategy":"process"},"env":{"A":1},"healthcheck":{"type":"http","port":8080}}`,
	}
	for name, body := range bad {
		if _, err := DecodeRecipe([]byte(body)); err == nil {
			t.Errorf("%s: want an error for %s", name, body)
		}
	}
	tooLong := `{"executor":"host","host":{"strategy":"process"},"env":{"A":"` + strings.Repeat("x", 4097) + `"},"healthcheck":{"type":"http","port":8080}}`
	if _, err := DecodeRecipe([]byte(tooLong)); err == nil {
		t.Error("too long env value must be rejected")
	}
}

func TestDecodeRecipeRejectsSystemdHealthcheckWithoutUnit(t *testing.T) {
	_, err := DecodeRecipe([]byte(`{"executor":"host","host":{"strategy":"process"},"healthcheck":{"type":"systemd"}}`))
	if err == nil || !strings.Contains(err.Error(), "host.unit") {
		t.Fatalf("got %v, want an error mentioning host.unit", err)
	}
}

const testDownloadURL = "https://panel.example/api/agent/v1/artifacts/demo@1.0.0/download"

func validJob(exp int64) []byte {
	return []byte(`{"id":"job-0001","attempt":1,"type":"deploy","app":"demo","version":"1.0.0","agent_id":"agent_1",
		"artifact":{"id":"demo@1.0.0","sha256":"` + shaAB + `","size":10,"download_url":"` + testDownloadURL + `"},
		"recipe":` + minRecipe + `,"exp":` + strconv.FormatInt(exp, 10) + `,"signature":"c2ln"}`)
}

var shaAB = strings.Repeat("ab", 32)

func TestDecodeJobAcceptsValidJob(t *testing.T) {
	j, err := DecodeJob(validJob(1 << 40))
	if err != nil {
		t.Fatalf("DecodeJob: %v", err)
	}
	if j.Recipe.Host.Jar != "app.jar" || j.Recipe.Healthcheck.Retries != 12 {
		t.Fatalf("recipe defaults not filled: %+v", j.Recipe)
	}
}

func TestDecodeJobRejectsBadJobs(t *testing.T) {
	base := string(validJob(1 << 40))
	bad := map[string]string{
		"unknown field":    strings.Replace(base, `"signature"`, `"note":"x","signature"`, 1),
		"unknown type":     strings.Replace(base, `"type":"deploy"`, `"type":"shell"`, 1),
		"missing agent":    strings.Replace(base, `"agent_id":"agent_1",`, ``, 1),
		"bad app":          strings.Replace(base, `"app":"demo"`, `"app":"../demo"`, 1),
		"bad version":      strings.Replace(base, `"version":"1.0.0"`, `"version":"1.0.0/../../x"`, 1),
		"bad sha":          strings.Replace(base, shaAB, "abc", 1),
		"no download":      strings.Replace(base, `,"download_url":"`+testDownloadURL+`"`, ``, 1),
		"relative url":     strings.Replace(base, testDownloadURL, "/api/agent/v1/artifacts/demo@1.0.0/download", 1),
		"file url":         strings.Replace(base, testDownloadURL, "file:///tmp/artifact.tar.gz", 1),
		"ftp url":          strings.Replace(base, testDownloadURL, "ftp://panel.example/artifact.tar.gz", 1),
		"url without host": strings.Replace(base, testDownloadURL, "https:///artifact.tar.gz", 1),
		"bad recipe":       strings.Replace(base, `"strategy":"process"`, `"strategy":"shell"`, 1),
	}
	for name, body := range bad {
		if _, err := DecodeJob([]byte(body)); err == nil {
			t.Errorf("%s: want an error for %s", name, body)
		}
	}
}

func TestDecodeDebugJobAllowsLocalDownloadURL(t *testing.T) {
	body := []byte(strings.Replace(string(validJob(0)), testDownloadURL, "./artifact.tar.gz", 1))
	if _, err := DecodeJob(body); err == nil {
		t.Fatal("formal task protocol must reject relative download_url")
	}
	j, err := DecodeDebugJob(body)
	if err != nil || j.Artifact.DownloadURL != "./artifact.tar.gz" {
		t.Fatalf("DecodeDebugJob: job=%+v err=%v", j, err)
	}
	// 调试模式仍拒绝未知字段
	unknown := strings.Replace(string(body), `"signature"`, `"note":"x","signature"`, 1)
	if _, err := DecodeDebugJob([]byte(unknown)); err == nil {
		t.Fatal("debug decode must still reject unknown fields")
	}
}

func TestValidateName(t *testing.T) {
	for _, ok := range []string{"a", "demo", "mock-app", "1.0.0", "job_0001", "A.b-c_9"} {
		if err := ValidateName(ok, "name"); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"", ".hidden", "-leading", "a b", "a/b", `a\b`, "..", "with:colon", "with;semi", strings.Repeat("a", 65)} {
		if err := ValidateName(bad, "name"); err == nil {
			t.Errorf("%q: want an error", bad)
		}
	}
}

func TestSigningPayloadCoversEverySignedField(t *testing.T) {
	j, err := DecodeJob(validJob(1 << 40))
	if err != nil {
		t.Fatal(err)
	}
	base := string(j.SigningPayload())
	if !strings.HasPrefix(base, "job-0001|1|deploy|demo|1.0.0|agent_1|demo@1.0.0|"+shaAB+"|10|"+testDownloadURL+"|") ||
		!strings.HasSuffix(base, "|"+strconv.FormatInt(1<<40, 10)) {
		t.Fatalf("unexpected payload %q", base)
	}

	// 除签名外的每个字段改动后，签名内容都必须不同
	for name, tamper := range map[string]func(*Job){
		"attempt":        func(j *Job) { j.Attempt++ },
		"type":           func(j *Job) { j.Type = "rollback" },
		"app":            func(j *Job) { j.App = "other" },
		"version":        func(j *Job) { j.Version = "1.0.1" },
		"artifact id":    func(j *Job) { j.Artifact.ID = "demo@1.0.1" },
		"artifact size":  func(j *Job) { j.Artifact.Size++ },
		"download url":   func(j *Job) { j.Artifact.DownloadURL += "/other" },
		"recipe":         func(j *Job) { j.Recipe.RetainReleases = 2 },
		"recipe default": func(j *Job) { j.Recipe.Healthcheck.Retries = 11 },
		"exp":            func(j *Job) { j.Exp++ },
	} {
		changed := *j
		tamper(&changed)
		if string(changed.SigningPayload()) == base {
			t.Errorf("changing %s must change the signing payload", name)
		}
	}
}
