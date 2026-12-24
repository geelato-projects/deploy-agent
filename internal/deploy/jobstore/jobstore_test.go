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
