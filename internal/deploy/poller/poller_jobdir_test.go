package poller_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/geelato/deploy-agent/internal/deploy/api"
	"github.com/geelato/deploy-agent/internal/deploy/jobstore"
	"github.com/geelato/deploy-agent/internal/deploy/poller"
)

func TestAgentArchivesEachJobInRandomDirectory(t *testing.T) {
	h := newHarness(t)
	exe := &fakeExecutor{}
	start(t, h, poller.Options{Execute: exe.run, Open: nopOpen})

	view := deploy(t, h, "1.0.0")
	if view.Status != api.StatusSucceeded {
		t.Fatalf("job view: %+v", view)
	}

	jobsDir := filepath.Join(h.cfg.Paths.DataDir, "jobs")
	entries, err := os.ReadDir(jobsDir)
	if err != nil {
		t.Fatalf("read jobs dir: %v", err)
	}
	if len(entries) != 1 || !entries[0].IsDir() {
		t.Fatalf("jobs dir entries: %+v", entries)
	}
	jobDir := filepath.Join(jobsDir, entries[0].Name())
	for _, name := range []string{jobstore.JobFile, jobstore.AgentLog, jobstore.TaskLog, jobstore.ResultFile} {
		if _, err := os.Stat(filepath.Join(jobDir, name)); err != nil {
			t.Fatalf("missing %s: %v", name, err)
		}
	}

	rawJob, _ := os.ReadFile(filepath.Join(jobDir, jobstore.JobFile))
	var job api.Job
	if err := json.Unmarshal(rawJob, &job); err != nil {
		t.Fatalf("job.json invalid: %v", err)
	}
	if job.ID != view.ID || job.Type != api.TypeDeploy || job.Signature == "" || job.App != testApp {
		t.Fatalf("job.json content: %+v", job)
	}

	rawResult, _ := os.ReadFile(filepath.Join(jobDir, jobstore.ResultFile))
	var result api.CompleteRequest
	if err := json.Unmarshal(rawResult, &result); err != nil {
		t.Fatalf("result.json invalid: %v", err)
	}
	if result.Status != api.StatusSucceeded || result.Summary != "fake ok 1.0.0" {
		t.Fatalf("result.json content: %+v", result)
	}

	agentLog, _ := os.ReadFile(filepath.Join(jobDir, jobstore.AgentLog))
	agentText := string(agentLog)
	for _, want := range []string{"job claimed job=" + view.ID, "job execution started type=deploy", "job execution finished status=succeeded", "report result to panel ok"} {
		if !strings.Contains(agentText, want) {
			t.Fatalf("agent.log missing %q:\n%s", want, agentText)
		}
	}
	taskLog, _ := os.ReadFile(filepath.Join(jobDir, jobstore.TaskLog))
	taskText := string(taskLog)
	for _, want := range []string{"stage=download status=started", "stage=download status=succeeded message=fake", "fake log line"} {
		if !strings.Contains(taskText, want) {
			t.Fatalf("task.log missing %q:\n%s", want, taskText)
		}
	}

	// 同一 Agent 再执行一个任务，应生成第二个随机目录
	view2 := deploy(t, h, "1.0.1")
	if view2.Status != api.StatusSucceeded {
		t.Fatalf("second job view: %+v", view2)
	}
	time.Sleep(20 * time.Millisecond)
	entries, err = os.ReadDir(jobsDir)
	if err != nil || len(entries) != 2 {
		t.Fatalf("expected two job directories, got %d err=%v", len(entries), err)
	}
}

func TestRejectedAndReplayedJobsStillGetJobDirectories(t *testing.T) {
	h := newHarness(t)
	exe := &fakeExecutor{status: api.StatusFailed}
	start(t, h, poller.Options{Execute: exe.run, Open: nopOpen})
	view := deploy(t, h, "1.0.0")
	if view.Status != api.StatusFailed {
		t.Fatalf("job view: %+v", view)
	}
	jobsDir := filepath.Join(h.cfg.Paths.DataDir, "jobs")
	entries, err := os.ReadDir(jobsDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("jobs dir entries=%d err=%v", len(entries), err)
	}
	jobDir := filepath.Join(jobsDir, entries[0].Name())
	rawResult, err := os.ReadFile(filepath.Join(jobDir, jobstore.ResultFile))
	if err != nil {
		t.Fatal(err)
	}
	var result api.CompleteRequest
	if err := json.Unmarshal(rawResult, &result); err != nil || result.Status != api.StatusFailed || result.Error != "fake failure" {
		t.Fatalf("result.json content: %s err=%v", rawResult, err)
	}
	agentLog, _ := os.ReadFile(filepath.Join(jobDir, jobstore.AgentLog))
	if !strings.Contains(string(agentLog), "job execution finished status=failed") {
		t.Fatalf("agent.log: %s", agentLog)
	}
}
