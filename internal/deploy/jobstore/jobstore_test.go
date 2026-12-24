package jobstore

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/geelato/deploy-agent/internal/deploy/api"
)

func TestCreateWritesProtocolLogsAndResult(t *testing.T) {
	base := filepath.Join(t.TempDir(), "jobs")
	jd, err := Create(base, "job-0001")
	if err != nil {
		t.Fatal(err)
	}
	defer jd.Close()
	if jd.Path() == "" || !strings.HasPrefix(jd.Path(), base) {
		t.Fatalf("dir path: %q", jd.Path())
	}
	job := &api.Job{ID: "job-0001", Type: api.TypeDeploy, AgentID: "agent_1", Exp: 1, Signature: "sig"}
	raw, _ := json.Marshal(job)
	if err := jd.WriteJob(raw); err != nil {
		t.Fatal(err)
	}
	if err := jd.Agentf("job claimed id=%s", job.ID); err != nil {
		t.Fatal(err)
	}
	if err := jd.Agentf("line one\nline two"); err != nil {
		t.Fatal(err)
	}
	if err := jd.Task("stage=download status=succeeded\n"); err != nil {
		t.Fatal(err)
	}
	res := &api.CompleteRequest{Status: api.StatusSucceeded, Summary: "ok", StartedAt: 1, FinishedAt: 2}
	if err := jd.WriteResult(res); err != nil {
		t.Fatal(err)
	}
	if err := jd.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(jd.Path(), JobFile)); err != nil {
		t.Fatalf("job.json: %v", err)
	}
	jobData, _ := os.ReadFile(filepath.Join(jd.Path(), JobFile))
	var decoded api.Job
	if err := json.Unmarshal(jobData, &decoded); err != nil || decoded.ID != "job-0001" || decoded.Signature != "sig" {
		t.Fatalf("job.json: %s err=%v", jobData, err)
	}
	agentLog, _ := os.ReadFile(filepath.Join(jd.Path(), AgentLog))
	if !strings.Contains(string(agentLog), "job claimed id=job-0001") ||
		!strings.Contains(string(agentLog), "line one") ||
		!strings.Contains(string(agentLog), "line two") {
		t.Fatalf("agent.log: %q", agentLog)
	}
	if strings.Count(strings.TrimSpace(string(agentLog)), "\n") != 2 {
		t.Fatalf("agent.log line count: %q", agentLog)
	}
	taskLog, _ := os.ReadFile(filepath.Join(jd.Path(), TaskLog))
	if !strings.Contains(string(taskLog), "stage=download status=succeeded") {
		t.Fatalf("task.log: %q", taskLog)
	}
	resultData, _ := os.ReadFile(filepath.Join(jd.Path(), ResultFile))
	var got api.CompleteRequest
	if err := json.Unmarshal(resultData, &got); err != nil || got.Status != api.StatusSucceeded || got.Summary != "ok" {
		t.Fatalf("result.json: %s err=%v", resultData, err)
	}
}

func TestCreateAllocatesRandomDirectories(t *testing.T) {
	base := filepath.Join(t.TempDir(), "jobs")
	seen := map[string]bool{}
	for i := 0; i < 5; i++ {
		jd, err := Create(base, "job-0001")
		if err != nil {
			t.Fatal(err)
		}
		if seen[jd.Path()] {
			t.Fatalf("duplicate job dir %s", jd.Path())
		}
		seen[jd.Path()] = true
		if err := jd.Close(); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(base)
	if err != nil || len(entries) != 5 {
		t.Fatalf("jobs dir entries=%d err=%v", len(entries), err)
	}
}

func TestOpenExistingOverwritesLogsAndKeepsDir(t *testing.T) {
	dir := t.TempDir()
	jobPath := filepath.Join(dir, JobFile)
	original := []byte(`{"id":"job-0001"}` + "\n")
	if err := os.WriteFile(jobPath, original, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, AgentLog), []byte("old agent log\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, TaskLog), []byte("old task log\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	jd, err := OpenExisting(dir)
	if err != nil {
		t.Fatal(err)
	}
	if jd.Path() != dir {
		t.Fatalf("path = %q, want %q", jd.Path(), dir)
	}
	if err := jd.Agentf("new agent log"); err != nil {
		t.Fatal(err)
	}
	if err := jd.Task("new task log"); err != nil {
		t.Fatal(err)
	}
	res := &api.CompleteRequest{Status: api.StatusSucceeded, Summary: "ok"}
	if err := jd.WriteResult(res); err != nil {
		t.Fatal(err)
	}
	if err := jd.Close(); err != nil {
		t.Fatal(err)
	}
	jobData, _ := os.ReadFile(jobPath)
	if string(jobData) != string(original) {
		t.Fatalf("job.json was modified: %q", jobData)
	}
	agentLog, _ := os.ReadFile(filepath.Join(dir, AgentLog))
	if strings.Contains(string(agentLog), "old agent log") || !strings.Contains(string(agentLog), "new agent log") {
		t.Fatalf("agent.log = %q", agentLog)
	}
	taskLog, _ := os.ReadFile(filepath.Join(dir, TaskLog))
	if strings.Contains(string(taskLog), "old task log") || !strings.Contains(string(taskLog), "new task log") {
		t.Fatalf("task.log = %q", taskLog)
	}
	if _, err := os.Stat(filepath.Join(dir, ResultFile)); err != nil {
		t.Fatal(err)
	}
	// 目录里只新增日志与结果文件，不创建随机子目录
	entries, _ := os.ReadDir(dir)
	if len(entries) != 4 {
		t.Fatalf("entries = %d, want 4", len(entries))
	}
	// 重开时日志再次覆盖，不追加旧内容
	jd, err = OpenExisting(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := jd.Agentf("second run"); err != nil {
		t.Fatal(err)
	}
	jd.Close()
	agentLog, _ = os.ReadFile(filepath.Join(dir, AgentLog))
	if strings.Contains(string(agentLog), "new agent log") || !strings.Contains(string(agentLog), "second run") {
		t.Fatalf("reopened agent.log = %q", agentLog)
	}
}

func TestOpenExistingRejectsMissingOrFile(t *testing.T) {
	if _, err := OpenExisting(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("missing dir must fail")
	}
	file := filepath.Join(t.TempDir(), "file")
	os.WriteFile(file, []byte("x"), 0o600)
	if _, err := OpenExisting(file); err == nil {
		t.Fatal("file path must fail")
	}
}

func TestNilDirIsSafe(t *testing.T) {
	var jd *Dir
	if jd.Path() != "" {
		t.Fatal("nil path")
	}
	if err := jd.WriteJob([]byte("{}")); err != nil {
		t.Fatal(err)
	}
	if err := jd.Agentf("x"); err != nil {
		t.Fatal(err)
	}
	if err := jd.Task("x"); err != nil {
		t.Fatal(err)
	}
	if err := jd.WriteResult(&api.CompleteRequest{}); err != nil {
		t.Fatal(err)
	}
	if err := jd.Close(); err != nil {
		t.Fatal(err)
	}
}
