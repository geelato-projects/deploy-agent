package poller_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/geelato/deploy-agent/internal/deploy/api"
	"github.com/geelato/deploy-agent/internal/deploy/artifact"
	"github.com/geelato/deploy-agent/internal/deploy/config"
	"github.com/geelato/deploy-agent/internal/deploy/executor"
	"github.com/geelato/deploy-agent/internal/deploy/mockpanel"
	"github.com/geelato/deploy-agent/internal/deploy/panelclient"
	"github.com/geelato/deploy-agent/internal/deploy/poller"
	"github.com/geelato/deploy-agent/internal/deploy/store"
)

const (
	enrollToken = "enroll-once"
	testApp     = "demo"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func waitFor(t *testing.T, limit time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

type harness struct {
	cfg   config.Config
	panel *mockpanel.Panel
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	dir := t.TempDir()
	artifacts := filepath.Join(dir, "artifacts")
	if err := os.MkdirAll(artifacts, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, version := range []string{"1.0.0", "1.0.1"} {
		var buf strings.Builder
		if err := artifact.Pack(&buf, artifact.JarFiles([]byte("fake jar"), map[string]string{"APP_PORT": "18099"})); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(artifacts, artifact.FileName(testApp, version)), []byte(buf.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	panel, err := mockpanel.New(mockpanel.Options{Addr: "127.0.0.1:0", ArtifactDir: artifacts, EnrollmentToken: enrollToken,
		LeaseTTL: 10 * time.Second, HeartbeatSec: 1}, quiet)
	if err != nil {
		t.Fatal(err)
	}
	if err := panel.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { panel.Close() })

	cfg := config.Default()
	cfg.Panel = config.PanelConfig{URL: panel.URL(), EnrollmentToken: enrollToken}
	cfg.Paths = config.PathsConfig{DataDir: filepath.Join(dir, "data"), AppsRoot: filepath.Join(dir, "apps"), SecretsDir: filepath.Join(dir, "secrets")}
	cfg.Runtime.HeartbeatIntervalSec = 1
	cfg.Runtime.ClaimHoldSec = 1
	cfg.Runtime.LeaseTTLSec = 10
	cfg.Runtime.LeaseRenewSec = 3
	cfg.Runtime.JobTimeoutSec = 30
	return &harness{cfg: cfg, panel: panel}
}

// fakeExecutor 记录领到的任务并上报两个阶段，不碰任何文件
type fakeExecutor struct {
	mu     sync.Mutex
	jobs   []*api.Job
	status string
}

func (f *fakeExecutor) run(_ context.Context, job *api.Job, rep executor.Reporter) api.CompleteRequest {
	f.mu.Lock()
	f.jobs = append(f.jobs, job)
	f.mu.Unlock()
	rep.Event(api.StageDownload, api.EventStarted, "")
	rep.Event(api.StageDownload, api.EventSucceeded, "fake")
	rep.Log("fake log line")
	status := f.status
	if status == "" {
		status = api.StatusSucceeded
	}
	res := api.CompleteRequest{Status: status, Summary: "fake ok " + job.Version, StartedAt: 1, FinishedAt: 2}
	if status != api.StatusSucceeded {
		res.Summary, res.Error = "", "fake failure"
	}
	return res
}

func (f *fakeExecutor) claimed() []*api.Job {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*api.Job(nil), f.jobs...)
}

func nopOpen(context.Context, *api.Job) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("artifact")), nil
}

// start 在后台运行 Agent，返回停止函数；测试结束时保证 Agent 先于面板退出
func start(t *testing.T, h *harness, opt poller.Options) (stop func() error, agent *poller.Agent) {
	t.Helper()
	agent, err := poller.New(&h.cfg, opt, quiet)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var runErr error
	go func() {
		runErr = agent.Run(ctx)
		close(done)
	}()
	stop = func() error {
		cancel()
		<-done
		return runErr
	}
	t.Cleanup(func() {
		stop()
		if err := agent.Close(); err != nil {
			t.Errorf("close agent: %v", err)
		}
	})
	return stop, agent
}

func deploy(t *testing.T, h *harness, version string) mockpanel.JobView {
	t.Helper()
	id, err := h.panel.CreateJob(testApp, version)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 15*time.Second, func() bool {
		v, _ := h.panel.Job(id)
		return v.Status == api.StatusSucceeded || v.Status == api.StatusFailed
	})
	view, _ := h.panel.Job(id)
	return view
}

func TestAgentRegistersHeartbeatsAndRunsJobs(t *testing.T) {
	h := newHarness(t)
	exe := &fakeExecutor{}
	stop, agent := start(t, h, poller.Options{Execute: exe.run, Open: nopOpen})

	waitFor(t, 15*time.Second, func() bool {
		nodes := h.panel.Nodes()
		return len(nodes) == 1 && nodes[0].Status == "online" && nodes[0].Metrics != nil
	})
	if v, err := agent.CurrentVersion(testApp); err != nil || v != "" {
		t.Fatalf("before any deploy current = %q, %v", v, err)
	}

	for _, version := range []string{"1.0.0", "1.0.1"} {
		view := deploy(t, h, version)
		if view.Status != api.StatusSucceeded || view.Summary != "fake ok "+version || len(view.Stages) != 2 || view.AgentID == "" {
			t.Fatalf("job for %s: %+v", version, view)
		}
	}

	nodes := h.panel.Nodes()
	if len(nodes) != 1 {
		t.Fatalf("the agent registered %d times: %+v", len(nodes), nodes)
	}
	if got := exe.claimed(); len(got) != 2 || got[0].Version != "1.0.0" || got[1].Version != "1.0.1" || got[0].AgentID != nodes[0].AgentID {
		t.Fatalf("jobs executed: %+v", got)
	}

	// 身份落盘：之后重启靠它，不再注册
	dataDir := h.cfg.Paths.DataDir
	token, err := os.ReadFile(filepath.Join(dataDir, "token"))
	if err != nil || len(token) == 0 {
		t.Fatalf("token file: %v %q", err, token)
	}
	var identity struct {
		AgentID        string `json:"agent_id"`
		PanelURL       string `json:"panel_url"`
		PanelPublicKey string `json:"panel_public_key"`
	}
	raw, err := os.ReadFile(filepath.Join(dataDir, "identity.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &identity); err != nil || identity.AgentID != nodes[0].AgentID || identity.PanelURL != h.panel.URL() {
		t.Fatalf("identity: %s (%v)", raw, err)
	}
	if pub, err := hex.DecodeString(identity.PanelPublicKey); err != nil || len(pub) != ed25519.PublicKeySize {
		t.Fatalf("panel public key in identity: %q", identity.PanelPublicKey)
	}

	if err := stop(); err != nil {
		t.Fatalf("Run returned %v after cancel", err)
	}
}

func TestAgentRestartsWithItsStoredIdentity(t *testing.T) {
	h := newHarness(t)
	exe := &fakeExecutor{}
	stop, _ := start(t, h, poller.Options{Execute: exe.run, Open: nopOpen})
	if view := deploy(t, h, "1.0.0"); view.Status != api.StatusSucceeded {
		t.Fatalf("first run: %+v", view)
	}
	stop()

	// 一次性令牌已经用掉：重启后只能靠落盘的身份继续工作
	h.cfg.Panel.EnrollmentToken = ""
	stop, _ = start(t, h, poller.Options{Execute: exe.run, Open: nopOpen})
	if view := deploy(t, h, "1.0.1"); view.Status != api.StatusSucceeded {
		t.Fatalf("second run: %+v", view)
	}
	if nodes := h.panel.Nodes(); len(nodes) != 1 {
		t.Fatalf("restart must not register a second node: %+v", nodes)
	}
	if err := stop(); err != nil {
		t.Fatalf("Run returned %v after cancel", err)
	}
}

func TestAgentReplaysAFinishedJobFromTheLocalStore(t *testing.T) {
	h := newHarness(t)
	// 上一次执行的结果已经在本地库里（比如上报终态时面板没收到）
	st, err := store.Open(filepath.Join(h.cfg.Paths.DataDir, "deploy.db"), quiet)
	if err != nil {
		t.Fatal(err)
	}
	if _, isReplay, err := st.Begin("job-0001", testApp, "1.0.0"); err != nil || isReplay {
		t.Fatalf("seed: isReplay=%v err=%v", isReplay, err)
	}
	if err := st.Finish("job-0001", &api.CompleteRequest{Status: api.StatusSucceeded, Summary: "stored earlier", StartedAt: 1, FinishedAt: 2}); err != nil {
		t.Fatal(err)
	}
	st.Close()

	exe := &fakeExecutor{}
	start(t, h, poller.Options{Execute: exe.run, Open: nopOpen})
	view := deploy(t, h, "1.0.0")
	if view.Status != api.StatusSucceeded || view.Summary != "stored earlier" {
		t.Fatalf("job view: %+v", view)
	}
	if len(exe.claimed()) != 0 {
		t.Fatalf("a finished job was executed again: %+v", exe.claimed())
	}
}

func TestAgentRunsAgainAJobInterruptedByAnEarlierExit(t *testing.T) {
	h := newHarness(t)
	// 记录停在 running：进程被杀时留下的
	st, err := store.Open(filepath.Join(h.cfg.Paths.DataDir, "deploy.db"), quiet)
	if err != nil {
		t.Fatal(err)
	}
	st.Begin("job-0001", testApp, "1.0.0")
	st.Close()

	exe := &fakeExecutor{}
	start(t, h, poller.Options{Execute: exe.run, Open: nopOpen})
	view := deploy(t, h, "1.0.0")
	if view.Status != api.StatusSucceeded || view.Summary != "fake ok 1.0.0" {
		t.Fatalf("job view: %+v", view)
	}
	if len(exe.claimed()) != 1 {
		t.Fatalf("interrupted job was not executed again: %+v", exe.claimed())
	}
}

func TestAgentRejectsAJobWhoseSignatureDoesNotVerify(t *testing.T) {
	h := newHarness(t)
	anon, err := panelclient.New(h.panel.URL(), "", quiet)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := anon.Register(context.Background(), &api.RegisterRequest{EnrollmentToken: enrollToken, Hostname: "host-a", Os: "linux", Arch: "amd64", AgentVersion: "test"})
	if err != nil {
		t.Fatal(err)
	}
	// 真令牌配上另一把公钥：面板下发的任务验签必然失败，Agent 必须拒绝执行
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	identity, _ := json.Marshal(map[string]string{"agent_id": resp.AgentID, "panel_url": h.panel.URL(), "panel_public_key": hex.EncodeToString(pub)})
	dataDir := h.cfg.Paths.DataDir
	os.MkdirAll(dataDir, 0o700)
	os.WriteFile(filepath.Join(dataDir, "token"), []byte(resp.Token), 0o600)
	os.WriteFile(filepath.Join(dataDir, "identity.json"), identity, 0o600)
	h.cfg.Panel.EnrollmentToken = ""

	exe := &fakeExecutor{}
	stop, _ := start(t, h, poller.Options{Execute: exe.run, Open: nopOpen})
	view := deploy(t, h, "1.0.0")
	if view.Status != api.StatusFailed || !strings.HasPrefix(view.Error, "rejected: ") {
		t.Fatalf("job view: %+v", view)
	}
	if len(exe.claimed()) != 0 {
		t.Fatalf("a job with a bad signature was executed: %+v", exe.claimed())
	}
	if err := stop(); err != nil {
		t.Fatalf("a rejected job must not stop the agent: %v", err)
	}
}

func TestAgentReportsAFailedJobWithoutStopping(t *testing.T) {
	h := newHarness(t)
	exe := &fakeExecutor{status: api.StatusFailed}
	start(t, h, poller.Options{Execute: exe.run, Open: nopOpen})
	view := deploy(t, h, "1.0.0")
	if view.Status != api.StatusFailed || view.Error != "fake failure" {
		t.Fatalf("job view: %+v", view)
	}
	if view2 := deploy(t, h, "1.0.1"); view2.Status != api.StatusFailed {
		t.Fatalf("the agent must keep working after a failed job: %+v", view2)
	}
}

func TestRunFailsWhenThePanelRejectsTheStoredToken(t *testing.T) {
	h := newHarness(t)
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	identity, _ := json.Marshal(map[string]string{"agent_id": "agent_old", "panel_url": h.panel.URL(), "panel_public_key": hex.EncodeToString(pub)})
	dataDir := h.cfg.Paths.DataDir
	os.MkdirAll(dataDir, 0o700)
	os.WriteFile(filepath.Join(dataDir, "token"), []byte("forged"), 0o600)
	os.WriteFile(filepath.Join(dataDir, "identity.json"), identity, 0o600)
	h.cfg.Panel.EnrollmentToken = ""

	agent, err := poller.New(&h.cfg, poller.Options{}, quiet)
	if err != nil {
		t.Fatal(err)
	}
	defer agent.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := agent.Run(ctx); !errors.Is(err, panelclient.ErrUnauthorized) {
		t.Fatalf("Run returned %v, want ErrUnauthorized", err)
	}
}

func TestRunFailsWithoutAnEnrollmentToken(t *testing.T) {
	h := newHarness(t)
	h.cfg.Panel.EnrollmentToken = ""
	agent, err := poller.New(&h.cfg, poller.Options{}, quiet)
	if err != nil {
		t.Fatal(err)
	}
	defer agent.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	err = agent.Run(ctx)
	if err == nil || !strings.Contains(err.Error(), "enrollment_token") {
		t.Fatalf("Run returned %v, want an error about the missing enrollment token", err)
	}
}

func TestNewRecoversJobsInterruptedByAnEarlierExit(t *testing.T) {
	h := newHarness(t)
	st, err := store.Open(filepath.Join(h.cfg.Paths.DataDir, "deploy.db"), quiet)
	if err != nil {
		t.Fatal(err)
	}
	st.Begin("job-0001", testApp, "1.0.0")
	st.Close()

	agent, err := poller.New(&h.cfg, poller.Options{}, quiet)
	if err != nil {
		t.Fatal(err)
	}
	defer agent.Close()

	st, err = store.Open(filepath.Join(h.cfg.Paths.DataDir, "deploy.db"), quiet)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	row, err := st.Get("job-0001")
	if err != nil || row.Status != store.StatusInterrupted {
		t.Fatalf("job left in running state: %+v %v", row, err)
	}
}
