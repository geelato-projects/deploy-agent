package executor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/geelato/deploy-agent/internal/deploy/api"
)

func uninstallJob(app string) *api.Job {
	job := &api.Job{
		ID: "job-uninstall", Type: api.TypeUninstall, App: app, AgentID: "agent_test",
		Recipe: api.Recipe{Executor: api.ExecutorHost, Host: api.HostConfig{Strategy: api.StrategyProcess}},
	}
	if err := job.Validate(); err != nil {
		panic(err)
	}
	return job
}

func TestRunUninstallRemovesAppDir(t *testing.T) {
	e, appDir := newAppDir(t)
	releases := filepath.Join(appDir, "releases")
	if err := os.MkdirAll(filepath.Join(releases, "1.0.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := replaceLink(filepath.Join(appDir, "current"), filepath.Join("releases", "1.0.0"), filepath.Join(releases, "1.0.0")); err != nil {
		t.Fatal(err)
	}

	rep := &recordingReporter{}
	res := e.RunUninstall(context.Background(), uninstallJob(testApp), rep)

	if res.Status != api.StatusSucceeded || !strings.Contains(res.Summary, "was 1.0.0") {
		t.Fatalf("result %+v", res)
	}
	if got := rep.outline(); !equal(got, []string{"precheck:succeeded", "stop:succeeded", "remove:succeeded"}) {
		t.Fatalf("stages %v", got)
	}
	if fileExists(appDir) {
		t.Fatalf("%s still exists after uninstall", appDir)
	}
	// 卸载后再查：current 已不存在，视为空
	if v, err := e.CurrentVersion(testApp); err != nil || v != "" {
		t.Fatalf("current after uninstall = %q, %v", v, err)
	}
}

func TestRunUninstallIsIdempotent(t *testing.T) {
	e, appDir := newAppDir(t)
	_ = appDir

	res := e.RunUninstall(context.Background(), uninstallJob(testApp), &recordingReporter{})
	if res.Status != api.StatusSucceeded || !strings.Contains(res.Summary, "uninstalled") || strings.Contains(res.Summary, "was ") {
		t.Fatalf("result %+v", res)
	}
}

func TestRunUninstallReportsStopFailure(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns a subprocess")
	}
	e, appDir := newAppDir(t)
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		t.Fatal(err)
	}
	job := uninstallJob(testApp)
	// docker 策略且 compose 文件不存在：停止阶段必失败，应用目录必须保留
	job.Recipe = api.Recipe{Executor: api.ExecutorDocker, Docker: api.DockerConfig{ComposeFile: "compose.yaml"}}
	if err := job.Validate(); err != nil {
		t.Fatal(err)
	}

	res := e.RunUninstall(context.Background(), job, &recordingReporter{})
	if res.Status != api.StatusFailed || !strings.HasPrefix(res.Error, "stop:") {
		t.Fatalf("result %+v", res)
	}
	if !fileExists(appDir) {
		t.Fatal("app dir must survive a failed stop")
	}
}
