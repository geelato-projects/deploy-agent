package executor

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/geelato/deploy-agent/internal/deploy/api"
	"github.com/geelato/deploy-agent/internal/deploy/artifact"
)

func nodeRecipe() api.Recipe {
	return api.Recipe{
		Executor:       api.ExecutorHost,
		Host:           api.HostConfig{Strategy: api.StrategyProcess, Runtime: api.RuntimeNode, Entry: "server.js"},
		Healthcheck:    api.Healthcheck{Type: api.HealthHTTP, Port: 18099, IntervalSec: 1, Retries: 2},
		Precheck:       api.Precheck{MinFreeDiskMB: 64},
		RetainReleases: 3,
	}
}

func goRecipe() api.Recipe {
	return api.Recipe{
		Executor:       api.ExecutorHost,
		Host:           api.HostConfig{Strategy: api.StrategyProcess, Runtime: api.RuntimeGo, Entry: "app"},
		Healthcheck:    api.Healthcheck{Type: api.HealthHTTP, Port: 18099, IntervalSec: 1, Retries: 2},
		Precheck:       api.Precheck{MinFreeDiskMB: 64},
		RetainReleases: 3,
	}
}

func TestPrecheckChecksNodeRuntime(t *testing.T) {
	e, appDir := newAppDir(t)
	job := newJob(testVersion, []byte("x"), nodeRecipe())
	st := &runState{job: job, appDir: appDir, rep: &recordingReporter{}}

	// PATH 为空时 node 不可用
	t.Setenv("PATH", t.TempDir())
	if _, err := e.precheck(context.Background(), st); err == nil || !strings.Contains(err.Error(), "node not found") {
		t.Fatalf("precheck error = %v", err)
	}

	// 有 node 时 precheck 通过，并报告 node 路径
	calls := installFakeTool(t, "node")
	_ = calls
	msg, err := e.precheck(context.Background(), st)
	if err != nil || !strings.Contains(msg, "node ") {
		t.Fatalf("precheck msg=%q err=%v", msg, err)
	}
}

func TestPrecheckGoRuntimeNeedsNoExternalRuntime(t *testing.T) {
	e, appDir := newAppDir(t)
	job := newJob(testVersion, []byte("x"), goRecipe())
	st := &runState{job: job, appDir: appDir, rep: &recordingReporter{}}
	t.Setenv("PATH", t.TempDir())
	msg, err := e.precheck(context.Background(), st)
	if err != nil || !strings.Contains(msg, "go binary app") {
		t.Fatalf("precheck msg=%q err=%v", msg, err)
	}
}

func TestUnpackChecksRuntimeEntryFile(t *testing.T) {
	e, appDir := newAppDir(t)
	data := packedArtifact(t,
		artifact.File{Name: "server.js", Data: []byte("console.log('ok')")},
		artifact.File{Name: artifact.EnvFile, Data: []byte("APP_PORT=18102\n")},
	)
	job := newJob(testVersion, data, nodeRecipe())
	part := filepath.Join(appDir, "incoming", job.ID+".part")
	if err := os.MkdirAll(filepath.Dir(part), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(part, data, 0o644); err != nil {
		t.Fatal(err)
	}
	st := &runState{job: job, appDir: appDir, rep: &recordingReporter{}, part: part}
	if _, err := e.unpack(context.Background(), st); err != nil {
		t.Fatalf("unpack: %v", err)
	}
	if !fileExists(filepath.Join(appDir, "releases", testVersion, "server.js")) {
		t.Fatal("server.js was not unpacked")
	}

	// 缺少 entry 指定的文件时必须失败
	badData := packedArtifact(t, artifact.File{Name: "app.jar", Data: []byte("jar")})
	job2 := newJob("1.0.1", badData, nodeRecipe())
	part2 := filepath.Join(appDir, "incoming", job2.ID+".part")
	if err := os.WriteFile(part2, badData, 0o644); err != nil {
		t.Fatal(err)
	}
	st2 := &runState{job: job2, appDir: appDir, rep: &recordingReporter{}, part: part2}
	if _, err := e.unpack(context.Background(), st2); err == nil || !strings.Contains(err.Error(), "artifact has no server.js") {
		t.Fatalf("missing entry error = %v", err)
	}
}

func waitCalls(t *testing.T, calls func() []call, want int) []call {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := calls()
		if len(got) >= want {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d fake tool calls, got %+v", want, got)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestProcessReloaderStartsNodeEntry(t *testing.T) {
	calls := installFakeTool(t, "node")
	appDir := filepath.Join(t.TempDir(), "apps", "demo")
	job := &api.Job{ID: "job-node", App: "demo", Recipe: nodeRecipe()}
	e := New(Options{}, quiet)
	r, ok := e.reloader(job).(*processReloader)
	if !ok {
		t.Fatalf("reloader type %T", e.reloader(job))
	}
	msg, err := r.start(appDir)
	if err != nil || !strings.HasPrefix(msg, "pid ") {
		t.Fatalf("start msg=%q err=%v", msg, err)
	}
	got := waitCalls(t, calls, 1)
	if len(got[0].args) == 0 || !strings.HasSuffix(filepath.ToSlash(got[0].args), "/current/server.js") {
		t.Fatalf("node args = %q", got[0].args)
	}
	if !samePath(got[0].dir, filepath.Join(appDir, "shared")) {
		t.Fatalf("node cwd = %q", got[0].dir)
	}
	if err := r.Stop(context.Background(), appDir); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestProcessReloaderExecutesGoBinary(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(t.TempDir(), "calls.log")
	t.Setenv("EXECUTOR_FAKE_TOOL", logFile)

	entry := "app"
	if runtime.GOOS == "windows" {
		entry = "app.exe"
	}
	appDir := filepath.Join(t.TempDir(), "apps", "demo")
	cur := filepath.Join(appDir, "current")
	if err := os.MkdirAll(cur, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cur, entry), bin, 0o755); err != nil {
		t.Fatal(err)
	}
	recipe := goRecipe()
	recipe.Host.Entry = entry
	job := &api.Job{ID: "job-go", App: "demo", Recipe: recipe}
	e := New(Options{}, quiet)
	r := e.reloader(job).(*processReloader)
	msg, err := r.start(appDir)
	if err != nil || !strings.HasPrefix(msg, "pid ") {
		t.Fatalf("start msg=%q err=%v", msg, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		data, _ := os.ReadFile(logFile)
		if len(data) > 0 {
			lines := strings.Split(strings.TrimSpace(string(data)), "\n")
			dir, args, _ := strings.Cut(lines[len(lines)-1], "\t")
			if !samePath(dir, filepath.Join(appDir, "shared")) || args != "" {
				t.Fatalf("go binary cwd=%q args=%q", dir, args)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("go binary did not run")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := r.Stop(context.Background(), appDir); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestProcessReloaderRedactsJVMSecrets(t *testing.T) {
	r := &processReloader{secrets: []string{"hunter2", "ab"}}
	got := r.redactAll([]string{"-Dpassword=hunter2", "-Dflag=ab"})
	if got[0] != "-Dpassword=***" || got[1] != "-Dflag=ab" {
		t.Fatalf("redacted = %v", got)
	}
}
