package executor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/geelato/deploy-agent/internal/deploy/api"
)

func TestCommandTemplates(t *testing.T) {
	if got := strings.Join(systemdArgs("restart", "geelato-app@demo"), " "); got != "sudo -n systemctl restart geelato-app@demo" {
		t.Fatalf("systemdArgs: %v", got)
	}
	verbs := []string{"up", "-d", "--remove-orphans"}
	want := []string{"docker", "compose", "-p", "demo", "-f", filepath.Join("current", "compose.yaml"), "up", "-d", "--remove-orphans"}
	if got := dockerArgs("demo", "compose.yaml", verbs...); !equal(got, want) {
		t.Fatalf("dockerArgs: %v", got)
	}
	// verbs 复用的是调用方传入的切片，不能被改写
	if !equal(verbs, []string{"up", "-d", "--remove-orphans"}) {
		t.Fatalf("caller's slice was modified: %v", verbs)
	}
	if got := dockerArgs("demo", "compose.yaml"); len(got) != 6 {
		t.Fatalf("dockerArgs without verbs: %v", got)
	}
}

func TestReloaderIsChosenByRecipe(t *testing.T) {
	e := New(Options{}, quiet)

	systemd := &api.Job{App: "demo", Recipe: api.Recipe{Executor: api.ExecutorHost, Host: api.HostConfig{Strategy: api.StrategySystemd, Unit: "geelato-app@demo"}}}
	if r, ok := e.reloader(systemd).(*systemdReloader); !ok || r.unit != "geelato-app@demo" {
		t.Fatalf("systemd recipe picked %T", e.reloader(systemd))
	}
	process := &api.Job{App: "demo", Recipe: processRecipe(8080, 1)}
	if _, ok := e.reloader(process).(*processReloader); !ok {
		t.Fatalf("process recipe picked %T", e.reloader(process))
	}
	docker := &api.Job{App: "demo", Recipe: dockerRecipe()}
	if r, ok := e.reloader(docker).(*dockerReloader); !ok || r.app != "demo" || r.composeFile != "compose.yaml" {
		t.Fatalf("docker recipe picked %T", e.reloader(docker))
	}
}

func TestSystemdReloadAndStopGoThroughSudo(t *testing.T) {
	calls := installFakeTool(t, "sudo")
	job := &api.Job{App: "demo", Recipe: api.Recipe{Executor: api.ExecutorHost, Host: api.HostConfig{Strategy: api.StrategySystemd, Unit: "geelato-app@demo"}}}
	e := New(Options{}, quiet)
	st := &runState{job: job, appDir: t.TempDir(), rep: &recordingReporter{}}

	msg, err := e.reload(context.Background(), st)
	if err != nil || msg != "restarted geelato-app@demo" {
		t.Fatalf("reload: %q %v", msg, err)
	}
	if err := e.Stop(context.Background(), job); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	got := calls()
	if len(got) != 2 || got[0].args != "-n systemctl restart geelato-app@demo" || got[1].args != "-n systemctl stop geelato-app@demo" {
		t.Fatalf("commands run: %+v", got)
	}
}

func TestDockerReloadPullsThenBringsUpCompose(t *testing.T) {
	calls := installFakeTool(t, "docker")
	appDir := filepath.Join(t.TempDir(), "apps", "demo")
	if err := os.MkdirAll(filepath.Join(appDir, "releases", "1.0.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	e := New(Options{AppsRoot: filepath.Dir(appDir)}, quiet)
	st := &runState{job: &api.Job{App: "demo", Recipe: dockerRecipe()}, appDir: appDir, rep: &recordingReporter{}}

	msg, err := e.reload(context.Background(), st)
	if err != nil || msg != "docker compose up to date" {
		t.Fatalf("reload: %q %v", msg, err)
	}
	if err := e.Stop(context.Background(), st.job); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	got := calls()
	compose := "compose -p demo -f " + filepath.Join("current", "compose.yaml")
	want := []string{compose + " pull", compose + " up -d --remove-orphans", compose + " stop"}
	if len(got) != len(want) {
		t.Fatalf("commands run: %+v", got)
	}
	for i, c := range got {
		if c.args != want[i] {
			t.Fatalf("command %d = %q, want %q", i, c.args, want[i])
		}
		if !samePath(c.dir, appDir) {
			t.Fatalf("command %d ran in %q, want %q", i, c.dir, appDir)
		}
	}
}

func TestDockerReloadPassesRecipeEnvToCompose(t *testing.T) {
	installFakeTool(t, "docker")
	envFile := filepath.Join(t.TempDir(), "captured-env.txt")
	t.Setenv("EXECUTOR_FAKE_ENV_KEY", "DEMO_ENV")
	t.Setenv("EXECUTOR_FAKE_ENV_FILE", envFile)

	recipe := dockerRecipe()
	recipe.Env = map[string]string{"DEMO_ENV": "prod-value", "OTHER": "x"}
	job := &api.Job{App: "demo", Recipe: recipe}
	appDir := filepath.Join(t.TempDir(), "apps", "demo")
	if err := os.MkdirAll(filepath.Join(appDir, "current"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "current", "compose.yaml"), []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e := New(Options{}, quiet)
	st := &runState{job: job, appDir: appDir, rep: &recordingReporter{}}
	if _, err := e.reload(context.Background(), st); err != nil {
		t.Fatalf("reload: %v", err)
	}
	data, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatalf("fake docker did not capture env: %v", err)
	}
	if string(data) != "prod-value" {
		t.Fatalf("docker compose env = %q, want prod-value", data)
	}
	if got := envList(recipe.Env); !equal(got, []string{"DEMO_ENV=prod-value", "OTHER=x"}) {
		t.Fatalf("envList = %v", got)
	}
}

func TestReloadFailureCarriesTheCommandAndItsOutput(t *testing.T) {
	calls := installFakeTool(t, "docker")
	t.Setenv("EXECUTOR_FAKE_TOOL_FAIL", "no configuration file provided: not found")
	appDir := filepath.Join(t.TempDir(), "apps", "demo")
	os.MkdirAll(appDir, 0o755)
	e := New(Options{}, quiet)
	st := &runState{job: &api.Job{App: "demo", Recipe: dockerRecipe()}, appDir: appDir, rep: &recordingReporter{}}

	_, err := e.reload(context.Background(), st)
	if err == nil || !strings.Contains(err.Error(), "docker compose -p demo -f "+filepath.Join("current", "compose.yaml")+" pull") ||
		!strings.Contains(err.Error(), "no configuration file provided") {
		t.Fatalf("reload error: %v", err)
	}
	if got := calls(); len(got) != 1 {
		t.Fatalf("compose up must not run after a failed pull: %+v", got)
	}
}
