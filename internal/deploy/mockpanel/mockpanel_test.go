package mockpanel_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/geelato/deploy-agent/internal/deploy/api"
	"github.com/geelato/deploy-agent/internal/deploy/artifact"
	"github.com/geelato/deploy-agent/internal/deploy/mockpanel"
	"github.com/geelato/deploy-agent/internal/deploy/panelclient"
	"github.com/geelato/deploy-agent/internal/deploy/signer"
)

const (
	enrollToken = "enroll-once"
	testApp     = "demo"
	appPort     = 18099
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func ctx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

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

func writeArtifact(t *testing.T, dir, version string, env map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := artifact.Pack(&buf, artifact.JarFiles([]byte("fake jar"), env)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, artifact.FileName(testApp, version)), buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func newPanel(t *testing.T, configure func(*mockpanel.Options)) (*mockpanel.Panel, string) {
	t.Helper()
	dir := t.TempDir()
	writeArtifact(t, dir, "1.0.0", map[string]string{"APP_PORT": strconv.Itoa(appPort)})
	writeArtifact(t, dir, "1.0.1", map[string]string{"APP_PORT": strconv.Itoa(appPort)})
	opts := mockpanel.Options{Addr: "127.0.0.1:0", ArtifactDir: dir, EnrollmentToken: enrollToken, LeaseTTL: time.Second, HeartbeatSec: 1}
	if configure != nil {
		configure(&opts)
	}
	p, err := mockpanel.New(opts, quiet)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	return p, dir
}

func tryRegister(t *testing.T, p *mockpanel.Panel, token string) (*panelclient.Client, *api.RegisterResponse, error) {
	t.Helper()
	anon, err := panelclient.New(p.URL(), "", quiet)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := anon.Register(ctx(t), &api.RegisterRequest{EnrollmentToken: token, Hostname: "host-a", Os: "linux", Arch: "amd64",
		AgentVersion: "test", Tags: []string{"edge"}})
	if err != nil {
		return nil, nil, err
	}
	return anon.WithToken(resp.Token), resp, nil
}

func registered(t *testing.T, configure func(*mockpanel.Options)) (*mockpanel.Panel, string, *panelclient.Client, *api.RegisterResponse) {
	t.Helper()
	p, dir := newPanel(t, configure)
	c, resp, err := tryRegister(t, p, enrollToken)
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	return p, dir, c, resp
}

func TestEnrollmentTokenIsSingleUse(t *testing.T) {
	p, _ := newPanel(t, nil)
	_, resp, err := tryRegister(t, p, enrollToken)
	if err != nil {
		t.Fatalf("first registration: %v", err)
	}
	pub, err := hex.DecodeString(resp.PanelPublicKey)
	if err != nil || len(pub) != ed25519.PublicKeySize || resp.AgentID == "" || resp.Token == "" || resp.HeartbeatIntervalSec != 1 {
		t.Fatalf("registration response %+v (%v)", resp, err)
	}

	for name, token := range map[string]string{"reused": enrollToken, "unknown": "not-a-token"} {
		_, _, err := tryRegister(t, p, token)
		if !errors.Is(err, panelclient.ErrUnauthorized) {
			t.Errorf("%s token: got %v, want 401", name, err)
		}
	}
	if len(p.Nodes()) != 1 {
		t.Fatalf("registered nodes: %+v", p.Nodes())
	}
}

func TestAgentEndpointsRejectBadTokens(t *testing.T) {
	p, _ := newPanel(t, nil)
	for name, token := range map[string]string{"empty": "", "forged": "deadbeef"} {
		c, _ := panelclient.New(p.URL(), token, quiet)
		if _, err := c.Heartbeat(ctx(t), &api.HeartbeatRequest{}); !errors.Is(err, panelclient.ErrUnauthorized) {
			t.Errorf("%s token, heartbeat: %v", name, err)
		}
		if _, err := c.Claim(ctx(t), time.Second); !errors.Is(err, panelclient.ErrUnauthorized) {
			t.Errorf("%s token, claim: %v", name, err)
		}
	}
}

func TestHeartbeatUpdatesTheNode(t *testing.T) {
	p, _, c, resp := registered(t, nil)
	if nodes := p.Nodes(); len(nodes) != 1 || nodes[0].Status != "offline" || nodes[0].AgentID != resp.AgentID ||
		nodes[0].Hostname != "host-a" || len(nodes[0].Tags) != 1 {
		t.Fatalf("before any heartbeat: %+v", nodes)
	}

	hr, err := c.Heartbeat(ctx(t), &api.HeartbeatRequest{Ts: 1, Metrics: api.Metrics{CPUPercent: 12.5, MemPercent: 40, UptimeSec: 99}})
	if err != nil || hr.HeartbeatIntervalSec != 1 {
		t.Fatalf("heartbeat: %+v %v", hr, err)
	}
	node := p.Nodes()[0]
	if node.Status != "online" || node.LastHeartbeat == nil || node.Metrics == nil || node.Metrics.CPUPercent != 12.5 ||
		node.Metrics.UptimeSec != 99 || node.Os != "linux" || node.Arch != "amd64" || node.AgentVersion != "test" {
		t.Fatalf("after heartbeat: %+v", node)
	}
}

func TestClaimHoldsTheConnectionWhenThereIsNoJob(t *testing.T) {
	_, _, c, _ := registered(t, nil)
	started := time.Now()
	job, err := c.Claim(ctx(t), time.Second)
	if err != nil || job != nil {
		t.Fatalf("claim: %+v %v", job, err)
	}
	if held := time.Since(started); held < 900*time.Millisecond || held > 5*time.Second {
		t.Fatalf("claim returned after %v, want about 1s", held)
	}
}

func TestClaimReturnsANewJobWithoutWaiting(t *testing.T) {
	p, dir, c, resp := registered(t, nil)
	type outcome struct {
		job  *api.Job
		err  error
		took time.Duration
	}
	done := make(chan outcome, 1)
	started := time.Now()
	go func() {
		job, err := c.Claim(context.Background(), 5*time.Second)
		done <- outcome{job, err, time.Since(started)}
	}()
	time.Sleep(300 * time.Millisecond)
	id, err := p.CreateJob(testApp, "1.0.1")
	if err != nil {
		t.Fatal(err)
	}
	out := <-done
	if out.err != nil || out.job == nil {
		t.Fatalf("claim: %+v", out)
	}
	if out.took > 3*time.Second {
		t.Fatalf("claim waited %v although a job was created after 300ms", out.took)
	}

	job := out.job
	if job.ID != id || job.Type != api.TypeDeploy || job.App != testApp || job.Version != "1.0.1" ||
		job.AgentID != resp.AgentID || job.Attempt != 1 {
		t.Fatalf("claimed job: %+v", job)
	}
	data, err := os.ReadFile(filepath.Join(dir, artifact.FileName(testApp, "1.0.1")))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if job.Artifact.ID != testApp+"@1.0.1" || job.Artifact.SHA256 != hex.EncodeToString(sum[:]) || job.Artifact.Size != int64(len(data)) ||
		!strings.HasSuffix(job.Artifact.DownloadURL, "/api/agent/v1/artifacts/demo@1.0.1/download") {
		t.Fatalf("artifact in job: %+v", job.Artifact)
	}
	if job.Recipe.Executor != api.ExecutorHost || job.Recipe.Host.Strategy != api.StrategyProcess || job.Recipe.Healthcheck.Port != appPort {
		t.Fatalf("recipe in job: %+v", job.Recipe)
	}
	if job.Exp <= time.Now().Unix() {
		t.Fatalf("job is already expired: %d", job.Exp)
	}
	pub, err := hex.DecodeString(resp.PanelPublicKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := signer.Verify(pub, job); err != nil {
		t.Fatalf("job signature: %v", err)
	}

	// 已被领走的任务不会再发给别人；也没有第二个待领任务
	if again, err := c.Claim(ctx(t), 0); err != nil || again != nil {
		t.Fatalf("second claim: %+v %v", again, err)
	}
	view, ok := p.Job(id)
	if !ok || view.Status != mockpanel.StatusClaimed {
		t.Fatalf("job after claim: %+v", view)
	}
}

func TestLeaseRenewalKeepsTheJobAndExpiryRequeuesThenFails(t *testing.T) {
	p, _, c, _ := registered(t, func(o *mockpanel.Options) { o.LeaseTTL = 300 * time.Millisecond })
	id, err := p.CreateJob(testApp, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	job, err := c.Claim(ctx(t), 5*time.Second)
	if err != nil || job == nil {
		t.Fatalf("claim: %+v %v", job, err)
	}

	// 持续续租：任务一直归这个 Agent
	for i := 0; i < 9; i++ {
		if err := c.RenewLease(ctx(t), job.ID); err != nil {
			t.Fatalf("renew %d: %v", i, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if v, _ := p.Job(id); v.Status != mockpanel.StatusRunning {
		t.Fatalf("job status while renewing: %s", v.Status)
	}

	// 不再续租：租约过期后任务回到待领，连续三次后判定失败
	for attempt := 2; attempt <= 3; attempt++ {
		waitFor(t, 5*time.Second, func() bool { v, _ := p.Job(id); return v.Status == mockpanel.StatusPending })
		if v, _ := p.Job(id); v.Attempt != attempt-1 {
			t.Fatalf("after expiry %d: attempt counter = %d", attempt-1, v.Attempt)
		}
		if job, err = c.Claim(ctx(t), 5*time.Second); err != nil || job == nil || job.Attempt != attempt {
			t.Fatalf("claim after expiry %d: %+v %v", attempt-1, job, err)
		}
	}
	waitFor(t, 5*time.Second, func() bool { v, _ := p.Job(id); return v.Status == api.StatusFailed })

	view, _ := p.Job(id)
	if !strings.Contains(view.Error, "lease expired 3 times") || view.FinishedAt == nil {
		t.Fatalf("job after three expiries: %+v", view)
	}
	expired := 0
	for _, e := range view.Stages {
		if e.Stage == "lease" && e.Status == api.EventFailed {
			expired++
		}
	}
	if expired != 3 {
		t.Fatalf("lease events on the timeline: %d, want 3 (%+v)", expired, view.Stages)
	}
}

func TestEventsLogsAndResultBuildTheTimeline(t *testing.T) {
	p, _, c, _ := registered(t, nil)
	id, err := p.CreateJob(testApp, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	job, err := c.Claim(ctx(t), 5*time.Second)
	if err != nil || job == nil {
		t.Fatalf("claim: %+v %v", job, err)
	}

	stages := []api.Event{
		{Stage: api.StagePrecheck, Status: api.EventStarted},
		{Stage: api.StagePrecheck, Status: api.EventSucceeded, Message: "free disk 89840 MB"},
		{Stage: api.StageDownload, Status: api.EventStarted},
		{Stage: api.StageDownload, Status: api.EventFailed, Message: "sha256 mismatch"},
	}
	for _, e := range stages {
		if err := c.Event(ctx(t), job.ID, e); err != nil {
			t.Fatalf("event %+v: %v", e, err)
		}
	}
	for _, lines := range [][]string{{"line 1", "line 2"}, {"line 3"}} {
		if err := c.Logs(ctx(t), job.ID, lines); err != nil {
			t.Fatalf("logs %v: %v", lines, err)
		}
	}

	done := &api.CompleteRequest{Status: api.StatusFailed, Error: "download: sha256 mismatch", StartedAt: 1000, FinishedAt: 2000,
		Rollback: &api.RollbackInfo{Performed: true, Version: "0.9.0", Healthy: true}}
	if err := c.Complete(ctx(t), job.ID, done); err != nil {
		t.Fatalf("complete: %v", err)
	}

	view, ok := p.Job(id)
	if !ok || view.Status != api.StatusFailed || view.Error != done.Error || view.StartedAt == nil || view.FinishedAt == nil {
		t.Fatalf("job view: %+v", view)
	}
	if view.Rollback == nil || !view.Rollback.Performed || view.Rollback.Version != "0.9.0" || !view.Rollback.Healthy {
		t.Fatalf("rollback in job view: %+v", view.Rollback)
	}
	if len(view.Stages) != len(stages) || view.Stages[3].Message != "sha256 mismatch" || view.Stages[3].At == 0 {
		t.Fatalf("stages in job view: %+v", view.Stages)
	}
	if jobs := p.Jobs(); len(jobs) != 1 || jobs[0].ID != id {
		t.Fatalf("jobs: %+v", jobs)
	}

	var payload struct {
		ID    string   `json:"id"`
		Lines []string `json:"lines"`
	}
	resp, err := http.Get(p.URL() + "/api/panel/v1/deployments/" + id + "/logs")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil || payload.ID != id ||
		strings.Join(payload.Lines, "|") != "line 1|line 2|line 3" {
		t.Fatalf("logs: %+v %v", payload, err)
	}

	// 终态之后，面板不再接受这个任务的任何上报
	var perr *panelclient.Error
	if err := c.Complete(ctx(t), job.ID, done); !errors.As(err, &perr) || perr.Status != http.StatusConflict {
		t.Fatalf("second complete: %v", err)
	}
	if err := c.Event(ctx(t), job.ID, api.Event{Stage: "cleanup", Status: api.EventSucceeded}); !errors.As(err, &perr) || perr.Status != http.StatusConflict {
		t.Fatalf("event after completion: %v", err)
	}
	if err := c.RenewLease(ctx(t), job.ID); !errors.As(err, &perr) || perr.Status != http.StatusConflict {
		t.Fatalf("lease after completion: %v", err)
	}
}

func TestDownloadServesTheArtifactToRegisteredAgents(t *testing.T) {
	p, dir, c, _ := registered(t, nil)
	if _, err := p.CreateJob(testApp, "1.0.0"); err != nil {
		t.Fatal(err)
	}
	job, err := c.Claim(ctx(t), 5*time.Second)
	if err != nil || job == nil {
		t.Fatalf("claim: %+v %v", job, err)
	}

	body, err := c.Download(ctx(t), job)
	if err != nil {
		t.Fatalf("download: %v", err)
	}
	data, err := io.ReadAll(body)
	body.Close()
	want, _ := os.ReadFile(filepath.Join(dir, artifact.FileName(testApp, "1.0.0")))
	if err != nil || !bytes.Equal(data, want) {
		t.Fatalf("downloaded %d bytes, artifact is %d bytes (%v)", len(data), len(want), err)
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != job.Artifact.SHA256 {
		t.Fatal("downloaded content does not match the sha256 in the job")
	}

	missing := *job
	missing.Artifact.DownloadURL = p.URL() + "/api/agent/v1/artifacts/nope@1.0.0/download"
	if _, err := c.Download(ctx(t), &missing); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("unknown artifact: %v", err)
	}
	anon, _ := panelclient.New(p.URL(), "", quiet)
	if _, err := anon.Download(ctx(t), job); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("download without token: %v", err)
	}
}

func TestRecipeComesFromRunEnvOrRecipeFile(t *testing.T) {
	// 没有提供 recipe 文件：Agent 自管进程，健康检查端口取 run.env 的 APP_PORT
	p, _ := newPanel(t, nil)
	r, ok := p.Recipe(testApp, "1.0.0")
	if !ok || r.Executor != api.ExecutorHost || r.Host.Strategy != api.StrategyProcess || r.Healthcheck.Port != appPort {
		t.Fatalf("default recipe: %+v (%v)", r, ok)
	}
	artifacts := p.Artifacts()
	if len(artifacts) != 2 || artifacts[0].Executor != api.ExecutorHost || artifacts[0].Strategy != api.StrategyProcess {
		t.Fatalf("artifacts: %+v", artifacts)
	}

	// 没有 APP_PORT 又没有 recipe 文件：拒绝加载，宁可不出任务也不猜端口
	dir := t.TempDir()
	writeArtifact(t, dir, "2.0.0", nil)
	if _, err := mockpanel.New(mockpanel.Options{ArtifactDir: dir}, quiet); err == nil || !strings.Contains(err.Error(), "APP_PORT") {
		t.Fatalf("artifact without APP_PORT: %v", err)
	}

	// 提供 <app>.recipe.json 就以它为准
	writeArtifact(t, dir, "2.0.1", nil)
	recipeFile := filepath.Join(dir, testApp+".recipe.json")
	os.WriteFile(recipeFile, []byte(`{"executor":"host","host":{"strategy":"systemd","unit":"geelato-app@demo"},"healthcheck":{"type":"systemd"}}`), 0o644)
	p2, err := mockpanel.New(mockpanel.Options{ArtifactDir: dir}, quiet)
	if err != nil {
		t.Fatal(err)
	}
	if r, ok := p2.Recipe(testApp, "2.0.1"); !ok || r.Host.Strategy != api.StrategySystemd || r.Host.Unit != "geelato-app@demo" {
		t.Fatalf("recipe from file: %+v (%v)", r, ok)
	}

	// recipe 文件里出现白名单之外的字段：拒绝加载
	os.WriteFile(recipeFile, []byte(`{"executor":"host","host":{"strategy":"process","command":"x"},"healthcheck":{"type":"http","port":80}}`), 0o644)
	if _, err := mockpanel.New(mockpanel.Options{ArtifactDir: dir}, quiet); err == nil {
		t.Fatal("recipe with an unknown field must be rejected")
	}
}

func TestPanelSideEndpoints(t *testing.T) {
	p, _ := newPanel(t, nil)
	type reply struct {
		status int
		body   string
	}
	call := func(method, path, body string) reply {
		t.Helper()
		req, err := http.NewRequest(method, p.URL()+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		return reply{resp.StatusCode, string(data)}
	}

	if r := call(http.MethodPost, "/api/panel/v1/deployments", `{"app":"demo","version":"9.9.9"}`); r.status != http.StatusNotFound {
		t.Errorf("deploy an unknown artifact: %+v", r)
	}
	if r := call(http.MethodPost, "/api/panel/v1/deployments", `not json`); r.status != http.StatusBadRequest {
		t.Errorf("bad request: %+v", r)
	}
	for _, path := range []string{"/api/panel/v1/deployments/job-9999", "/api/panel/v1/deployments/job-9999/logs"} {
		if r := call(http.MethodGet, path, ""); r.status != http.StatusNotFound {
			t.Errorf("GET %s: %+v", path, r)
		}
	}

	r := call(http.MethodPost, "/api/panel/v1/deployments", `{"app":"demo","version":"1.0.0"}`)
	if r.status != http.StatusCreated || !strings.Contains(r.body, `"id": "job-0001"`) {
		t.Fatalf("create deployment: %+v", r)
	}
	if r := call(http.MethodGet, "/api/panel/v1/deployments", ""); r.status != http.StatusOK || !strings.Contains(r.body, `"id": "job-0001"`) {
		t.Errorf("list deployments: %+v", r)
	}
	if r := call(http.MethodGet, "/api/panel/v1/deployments/job-0001", ""); r.status != http.StatusOK || !strings.Contains(r.body, `"status": "pending"`) {
		t.Errorf("get deployment: %+v", r)
	}
	if r := call(http.MethodGet, "/api/panel/v1/artifacts", ""); r.status != http.StatusOK || !strings.Contains(r.body, `"demo@1.0.0"`) {
		t.Errorf("list artifacts: %+v", r)
	}
	if r := call(http.MethodGet, "/api/panel/v1/nodes", ""); r.status != http.StatusOK || strings.TrimSpace(r.body) != "[]" {
		t.Errorf("nodes before registration: %+v", r)
	}
}

func TestSigningKeyIsPersistedAcrossRestarts(t *testing.T) {
	keyDir := t.TempDir()
	withKey := func(o *mockpanel.Options) { o.KeyDir = keyDir }
	a, _ := newPanel(t, withKey)
	_, respA, err := tryRegister(t, a, enrollToken)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := newPanel(t, withKey)
	_, respB, err := tryRegister(t, b, enrollToken)
	if err != nil {
		t.Fatal(err)
	}
	if respA.PanelPublicKey == "" || respA.PanelPublicKey != respB.PanelPublicKey {
		t.Fatalf("key changed across restarts: %s vs %s", respA.PanelPublicKey, respB.PanelPublicKey)
	}

	// 不指定 KeyDir 时每次启动换一把钥匙
	c, _ := newPanel(t, nil)
	_, respC, err := tryRegister(t, c, enrollToken)
	if err != nil {
		t.Fatal(err)
	}
	if respC.PanelPublicKey == respA.PanelPublicKey {
		t.Fatal("panels without KeyDir should not share a key")
	}
}
