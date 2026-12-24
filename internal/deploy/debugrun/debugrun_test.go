package debugrun

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/geelato/deploy-agent/internal/deploy/api"
	"github.com/geelato/deploy-agent/internal/deploy/config"
	"github.com/geelato/deploy-agent/internal/deploy/executor"
	"github.com/geelato/deploy-agent/internal/deploy/jobstore"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func debugConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg := config.Default()
	root := t.TempDir()
	cfg.Panel.URL = "http://127.0.0.1:8081"
	cfg.Agent.Roles = []string{config.RoleDeploy}
	cfg.Paths.DataDir = filepath.Join(root, "data")
	cfg.Paths.AppsRoot = filepath.Join(root, "apps")
	cfg.Paths.SecretsDir = filepath.Join(root, "secrets")
	cfg.Runtime.JobTimeoutSec = 30
	return &cfg
}

func writeJobFile(t *testing.T, dir string, job map[string]any) []byte {
	t.Helper()
	data, err := json.MarshalIndent(job, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	data = append(data, '\n')
	if err := os.WriteFile(filepath.Join(dir, jobstore.JobFile), data, 0o600); err != nil {
		t.Fatal(err)
	}
	return data
}

func deployJob(exp int64) map[string]any {
	return map[string]any{
		"id":       "debug-deploy-0001",
		"attempt":  1,
		"type":     api.TypeDeploy,
		"agent_id": "debug-local",
		"app":      "java-demo",
		"version":  "1.0.0",
		"artifact": map[string]any{
			"id":           "java-demo@1.0.0",
			"sha256":       strings.Repeat("a", 64),
			"size":         3,
			"download_url": "./artifact.tar.gz",
		},
		"recipe": map[string]any{
			"executor": "host",
			"host":     map[string]any{"strategy": "process", "jar": "app.jar"},
			"healthcheck": map[string]any{
				"type": "http", "port": 18101, "path": "/actuator/health", "interval_sec": 1, "retries": 3,
			},
			"env_files":       []string{},
			"precheck":        map[string]any{"min_free_disk_mb": 64},
			"retain_releases": 3,
		},
		"exp":       exp,
		"signature": "not-a-valid-signature",
	}
}

func TestRunWritesDebugLogsAndResultWithoutPanel(t *testing.T) {
	cfg := debugConfig(t)
	dir := t.TempDir()
	jobData := writeJobFile(t, dir, deployJob(time.Now().Add(-time.Hour).Unix()))

	var calls int
	var gotJob *api.Job
	res, err := RunWith(context.Background(), cfg, dir, quiet, Options{
		Execute: func(_ context.Context, job *api.Job, rep executor.Reporter) api.CompleteRequest {
			calls++
			gotJob = job
			rep.Event(api.StagePrecheck, api.EventSucceeded, "free disk 1000 MB")
			rep.Log("fake task execution line")
			return api.CompleteRequest{Status: api.StatusSucceeded, Summary: "fake deploy ok", StartedAt: 100, FinishedAt: 200}
		},
	})
	if err != nil {
		t.Fatalf("RunWith: %v", err)
	}
	if calls != 1 || gotJob == nil || gotJob.ID != "debug-deploy-0001" {
		t.Fatalf("execute calls=%d job=%+v", calls, gotJob)
	}
	if res.Status != api.StatusSucceeded || res.Summary != "fake deploy ok" {
		t.Fatalf("result: %+v", res)
	}
	if gotJob.Signature != "not-a-valid-signature" {
		t.Fatalf("job signature changed: %q", gotJob.Signature)
	}

	// job.json 保持原样
	after, err := os.ReadFile(filepath.Join(dir, jobstore.JobFile))
	if err != nil || string(after) != string(jobData) {
		t.Fatalf("job.json modified: err=%v content=%s", err, after)
	}
	// 所有输出文件都落在同一目录，没有随机子目录
	for _, name := range []string{jobstore.AgentLog, jobstore.TaskLog, jobstore.ResultFile} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("missing %s: %v", name, err)
		}
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 4 {
		t.Fatalf("job dir entries = %d, want 4", len(entries))
	}

	agentLog, _ := os.ReadFile(filepath.Join(dir, jobstore.AgentLog))
	for _, want := range []string{
		"DEBUG MODE: signature, expiry and role checks are skipped",
		"debug job loaded id=debug-deploy-0001",
		"job execution started type=deploy",
		"job execution finished status=succeeded",
		"result.json written status=succeeded",
	} {
		if !strings.Contains(string(agentLog), want) {
			t.Fatalf("agent.log missing %q:\n%s", want, agentLog)
		}
	}
	taskLog, _ := os.ReadFile(filepath.Join(dir, jobstore.TaskLog))
	for _, want := range []string{
		"stage=precheck status=succeeded message=free disk 1000 MB",
		"fake task execution line",
	} {
		if !strings.Contains(string(taskLog), want) {
			t.Fatalf("task.log missing %q:\n%s", want, taskLog)
		}
	}
	resultData, _ := os.ReadFile(filepath.Join(dir, jobstore.ResultFile))
	var stored api.CompleteRequest
	if err := json.Unmarshal(resultData, &stored); err != nil {
		t.Fatalf("result.json: %s err=%v", resultData, err)
	}
	if stored.Status != api.StatusSucceeded || stored.Summary != "fake deploy ok" || stored.StartedAt != 100 || stored.FinishedAt != 200 {
		t.Fatalf("result.json content: %+v", stored)
	}
	if strings.Contains(string(agentLog), "/data/") || strings.Contains(string(agentLog), "token") {
		t.Fatalf("debug run touched production data dir: %s", agentLog)
	}
}

func TestRunIgnoresRoleAndStoresFailedResult(t *testing.T) {
	cfg := debugConfig(t)
	root := t.TempDir()
	cfg.Ops.Safety.WhitelistPaths = []string{root}
	dir := t.TempDir()
	job := map[string]any{
		"id":        "debug-ops-0001",
		"attempt":   1,
		"type":      api.TypeOps,
		"agent_id":  "debug-local",
		"ops":       map[string]any{"mode": api.OpsModeTool, "tool": "disk_usage_check", "params": map[string]any{"path": root}},
		"exp":       0,
		"signature": "",
	}
	writeJobFile(t, dir, job)
	res, err := RunWith(context.Background(), cfg, dir, quiet, Options{
		Execute: func(_ context.Context, job *api.Job, rep executor.Reporter) api.CompleteRequest {
			// 调试模式跳过角色限制：cfg.roles 只有 deploy，仍然会执行 ops 任务
			if job.Type != api.TypeOps {
				t.Fatalf("job type = %q", job.Type)
			}
			rep.Event(api.StageValidate, api.EventFailed, "blocked")
			return api.CompleteRequest{Status: api.StatusFailed, Error: "fake failure"}
		},
	})
	if err != nil {
		t.Fatalf("RunWith: %v", err)
	}
	if res.Status != api.StatusFailed || res.Error != "fake failure" {
		t.Fatalf("result: %+v", res)
	}
	if res.StartedAt == 0 || res.FinishedAt == 0 {
		t.Fatalf("timestamps not filled: %+v", res)
	}
	resultData, _ := os.ReadFile(filepath.Join(dir, jobstore.ResultFile))
	var stored api.CompleteRequest
	if err := json.Unmarshal(resultData, &stored); err != nil || stored.Status != api.StatusFailed || stored.Error != "fake failure" {
		t.Fatalf("result.json: %s err=%v", resultData, err)
	}
	agentLog, _ := os.ReadFile(filepath.Join(dir, jobstore.AgentLog))
	if !strings.Contains(string(agentLog), "job execution finished status=failed") {
		t.Fatalf("agent.log: %s", agentLog)
	}
}

func TestRunRejectsMissingOrInvalidJobFile(t *testing.T) {
	cfg := debugConfig(t)
	if _, err := Run(context.Background(), cfg, t.TempDir(), quiet); err == nil || !strings.Contains(err.Error(), "job.json") {
		t.Fatalf("missing job.json error = %v", err)
	}

	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, jobstore.JobFile), []byte(`{"id":`), 0o600)
	if _, err := Run(context.Background(), cfg, dir, quiet); err == nil {
		t.Fatal("invalid JSON must fail")
	}

	dir2 := t.TempDir()
	bad := deployJob(0)
	bad["unknown_field"] = "x"
	writeJobFile(t, dir2, bad)
	if _, err := Run(context.Background(), cfg, dir2, quiet); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("unknown field error = %v", err)
	}

	if _, err := Run(context.Background(), cfg, "", quiet); err == nil {
		t.Fatal("empty dir must fail")
	}
}

func TestLocalArtifactOpenerSupportsRelativeAbsoluteFileAndHTTP(t *testing.T) {
	dir := t.TempDir()
	content := []byte("artifact-bytes")
	artifactPath := filepath.Join(dir, "artifact.tar.gz")
	if err := os.WriteFile(artifactPath, content, 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.tar.gz")
	os.WriteFile(outside, content, 0o600)

	read := func(job *api.Job) (string, error) {
		rc, err := localArtifactOpener(dir)(context.Background(), job)
		if err != nil {
			return "", err
		}
		defer rc.Close()
		data, err := io.ReadAll(rc)
		return string(data), err
	}
	for _, loc := range []string{"./artifact.tar.gz", "artifact.tar.gz"} {
		got, err := read(&api.Job{Artifact: api.Artifact{DownloadURL: loc}})
		if err != nil || got != string(content) {
			t.Fatalf("relative %q: got %q err=%v", loc, got, err)
		}
	}
	if got, err := read(&api.Job{Artifact: api.Artifact{DownloadURL: artifactPath}}); err != nil || got != string(content) {
		t.Fatalf("absolute: got %q err=%v", got, err)
	}
	fileURL := "file:///" + strings.TrimPrefix(filepath.ToSlash(artifactPath), "/")
	if runtime.GOOS != "windows" {
		fileURL = "file://" + filepath.ToSlash(artifactPath)
	}
	if got, err := read(&api.Job{Artifact: api.Artifact{DownloadURL: fileURL}}); err != nil || got != string(content) {
		t.Fatalf("file URL %q: got %q err=%v", fileURL, got, err)
	}
	if _, err := read(&api.Job{Artifact: api.Artifact{DownloadURL: "../escape.tar.gz"}}); err == nil || !strings.Contains(err.Error(), "escapes") {
		t.Fatalf("escape error = %v", err)
	}
	if _, err := read(&api.Job{Artifact: api.Artifact{DownloadURL: "../" + filepath.Base(t.TempDir()) + "/x"}}); err == nil {
		t.Fatal("escaping relative path must fail")
	}
	// 任务目录之外的绝对路径允许（本地调试特权）
	outsideURL := outside
	if got, err := read(&api.Job{Artifact: api.Artifact{DownloadURL: outsideURL}}); err != nil || got != string(content) {
		t.Fatalf("outside absolute: got %q err=%v", got, err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ok" {
			w.Write(content)
			return
		}
		http.Error(w, "nope", http.StatusNotFound)
	}))
	defer server.Close()
	if got, err := read(&api.Job{Artifact: api.Artifact{DownloadURL: server.URL + "/ok"}}); err != nil || got != string(content) {
		t.Fatalf("http ok: got %q err=%v", got, err)
	}
	if _, err := read(&api.Job{Artifact: api.Artifact{DownloadURL: server.URL + "/missing"}}); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("http missing error = %v", err)
	}
}
