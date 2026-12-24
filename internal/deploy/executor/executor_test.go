package executor

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/geelato/deploy-agent/internal/deploy/api"
	"github.com/geelato/deploy-agent/internal/deploy/artifact"
)

const (
	testApp     = "mock-app"
	testVersion = "1.0.0"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// 测试可执行文件兼作假的 docker / sudo：把被调用的参数与工作目录记到 EXECUTOR_FAKE_TOOL 指向的文件
func TestMain(m *testing.M) {
	if os.Getenv("EXECUTOR_FAKE_TOOL") != "" {
		fakeTool()
		return
	}
	os.Exit(m.Run())
}

func fakeTool() {
	f, err := os.OpenFile(os.Getenv("EXECUTOR_FAKE_TOOL"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		os.Exit(2)
	}
	defer f.Close()
	cwd, _ := os.Getwd()
	fmt.Fprintln(f, cwd+"\t"+strings.Join(os.Args[1:], " "))
	if key := os.Getenv("EXECUTOR_FAKE_ENV_KEY"); key != "" {
		if path := os.Getenv("EXECUTOR_FAKE_ENV_FILE"); path != "" {
			_ = os.WriteFile(path, []byte(os.Getenv(key)), 0o644)
		}
	}
	if failure := os.Getenv("EXECUTOR_FAKE_TOOL_FAIL"); failure != "" {
		fmt.Fprintln(os.Stderr, failure)
		os.Exit(1)
	}
	os.Exit(0)
}

// call 一次假工具被调用的记录
type call struct {
	dir  string
	args string
}

// installFakeTool 把测试程序自身复制成 PATH 上的 name，返回读取调用记录的函数
func installFakeTool(t *testing.T, name string) func() []call {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	// 只复制成目标工具名：测试二进制自身的扩展名（Windows 为 .exe，Linux 为 .test）不能带过去
	toolName := name
	if runtime.GOOS == "windows" {
		toolName += ".exe"
	}
	if err := os.WriteFile(filepath.Join(dir, toolName), data, 0o755); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(t.TempDir(), "calls.log")
	t.Setenv("EXECUTOR_FAKE_TOOL", logFile)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() []call {
		data, err := os.ReadFile(logFile)
		if err != nil {
			return nil
		}
		text := strings.TrimSuffix(string(data), "\n")
		if text == "" {
			return nil
		}
		lines := strings.Split(text, "\n")
		calls := make([]call, 0, len(lines))
		for _, line := range lines {
			dir, args, _ := strings.Cut(line, "\t")
			calls = append(calls, call{dir: dir, args: args})
		}
		return calls
	}
}

type recordingReporter struct {
	events []api.Event
	logs   []string
}

func (r *recordingReporter) Event(stage, status, message string) {
	r.events = append(r.events, api.Event{Stage: stage, Status: status, Message: message})
}

func (r *recordingReporter) Log(line string) { r.logs = append(r.logs, line) }

// outline 只保留有结果的阶段，形如 "download:succeeded"
func (r *recordingReporter) outline() []string {
	out := make([]string, 0, len(r.events))
	for _, e := range r.events {
		if e.Status != api.EventStarted {
			out = append(out, e.Stage+":"+e.Status)
		}
	}
	return out
}

func processRecipe(port, retries int) api.Recipe {
	return api.Recipe{
		Executor:       api.ExecutorHost,
		Host:           api.HostConfig{Strategy: api.StrategyProcess, Jar: "app.jar"},
		Healthcheck:    api.Healthcheck{Type: api.HealthHTTP, Port: port, IntervalSec: 1, Retries: retries},
		Precheck:       api.Precheck{MinFreeDiskMB: 64},
		RetainReleases: 3,
	}
}

// dockerRecipe 不依赖 java，用于只关心切换之前各阶段的测试
func dockerRecipe() api.Recipe {
	return api.Recipe{
		Executor:       api.ExecutorDocker,
		Docker:         api.DockerConfig{ComposeFile: "compose.yaml"},
		Healthcheck:    api.Healthcheck{Type: api.HealthTCP, Port: 18099, IntervalSec: 1, Retries: 2},
		Precheck:       api.Precheck{MinFreeDiskMB: 64},
		RetainReleases: 3,
	}
}

func packedArtifact(t *testing.T, files ...artifact.File) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := artifact.Pack(&buf, files); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func jarArtifact(t *testing.T, jar []byte, env map[string]string) []byte {
	t.Helper()
	return packedArtifact(t, artifact.JarFiles(jar, env)...)
}

// escapingArtifact 构造一个带 ../escape.txt 条目的制品，Pack 产不出这种内容
func escapingArtifact(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "../escape.txt", Size: 6, Mode: 0o644}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("pwned\n")); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func newJob(version string, data []byte, recipe api.Recipe) *api.Job {
	sum := sha256.Sum256(data)
	job := &api.Job{
		ID: "job-" + version, Type: api.TypeDeploy, App: testApp, Version: version, AgentID: "agent_test",
		Artifact: api.Artifact{ID: testApp + "@" + version, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data)), DownloadURL: "https://panel.example/download/" + version},
		Recipe:   recipe,
	}
	if err := job.Validate(); err != nil {
		panic(err)
	}
	return job
}

// serve 返回按制品 ID 提供内容的下载函数
func serve(bodies map[string][]byte) func(context.Context, *api.Job) (io.ReadCloser, error) {
	return func(_ context.Context, job *api.Job) (io.ReadCloser, error) {
		body, ok := bodies[job.Artifact.ID]
		if !ok {
			return nil, fmt.Errorf("no artifact %s", job.Artifact.ID)
		}
		return io.NopCloser(bytes.NewReader(body)), nil
	}
}

func merge(base map[string]string, kv ...string) map[string]string {
	out := maps.Clone(base)
	for i := 0; i+1 < len(kv); i += 2 {
		out[kv[i]] = kv[i+1]
	}
	return out
}

func newAppDir(t *testing.T) (*Executor, string) {
	t.Helper()
	root := t.TempDir()
	e := New(Options{AppsRoot: filepath.Join(root, "apps"), SecretsDir: filepath.Join(root, "secrets")}, quiet)
	return e, filepath.Join(root, "apps", testApp)
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func fileExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func listDir(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, len(entries))
	for _, en := range entries {
		out = append(out, en.Name())
	}
	return out
}

func samePath(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

func readMockJar(t *testing.T) []byte {
	t.Helper()
	jar, err := os.ReadFile(filepath.Join("..", "testdata", "mock-app", "app.jar"))
	if err != nil {
		t.Skipf("mock jar unavailable: %v", err)
	}
	return jar
}

func getBody(url string) (string, bool) {
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return string(body), true
}

func equal(a, b []string) bool {
	return strings.Join(a, "\x00") == strings.Join(b, "\x00")
}

func TestRunFailsAtDownloadWhenSha256Differs(t *testing.T) {
	e, appDir := newAppDir(t)
	data := jarArtifact(t, []byte("fake jar"), nil)
	job := newJob(testVersion, data, dockerRecipe())
	tampered := append([]byte(nil), data...)
	tampered[len(tampered)-1] ^= 0xff
	e.opt.Open = serve(map[string][]byte{job.Artifact.ID: tampered})

	rep := &recordingReporter{}
	res := e.Run(context.Background(), job, rep)

	if res.Status != api.StatusFailed || !strings.Contains(res.Error, "download: sha256 mismatch") {
		t.Fatalf("result %+v", res)
	}
	if res.Rollback != nil {
		t.Fatalf("nothing was switched, yet rollback info is %+v", res.Rollback)
	}
	if got := rep.outline(); !equal(got, []string{"precheck:succeeded", "download:failed"}) {
		t.Fatalf("stages %v", got)
	}
	if left := listDir(t, filepath.Join(appDir, "incoming")); len(left) != 0 {
		t.Fatalf("partial download left behind: %v", left)
	}
	if v, err := e.CurrentVersion(testApp); err != nil || v != "" {
		t.Fatalf("current = %q, %v", v, err)
	}
}

func TestRunFailsAtUnpackWhenAnEntryEscapes(t *testing.T) {
	e, appDir := newAppDir(t)
	data := escapingArtifact(t)
	job := newJob(testVersion, data, dockerRecipe())
	e.opt.Open = serve(map[string][]byte{job.Artifact.ID: data})

	rep := &recordingReporter{}
	res := e.Run(context.Background(), job, rep)

	if res.Status != api.StatusFailed || !strings.Contains(res.Error, `unpack: unpack job-1.0.0.part: entry "../escape.txt"`) {
		t.Fatalf("result %+v", res)
	}
	if got := rep.outline(); !equal(got, []string{"precheck:succeeded", "download:succeeded", "unpack:failed"}) {
		t.Fatalf("stages %v", got)
	}
	if fileExists(filepath.Join(filepath.Dir(appDir), "escape.txt")) || fileExists(filepath.Join(appDir, "escape.txt")) {
		t.Fatal("entry escaped the release dir")
	}
	if left := listDir(t, filepath.Join(appDir, "releases")); len(left) != 0 {
		t.Fatalf("staging dir left behind: %v", left)
	}
	if left := listDir(t, filepath.Join(appDir, "incoming")); len(left) != 0 {
		t.Fatalf("partial download left behind: %v", left)
	}
}

func TestRunFailsAtUnpackWhenArtifactLacksRequiredFile(t *testing.T) {
	e, appDir := newAppDir(t)
	data := packedArtifact(t, artifact.File{Name: "README.md", Data: []byte("no compose here")})
	job := newJob(testVersion, data, dockerRecipe())
	e.opt.Open = serve(map[string][]byte{job.Artifact.ID: data})

	rep := &recordingReporter{}
	res := e.Run(context.Background(), job, rep)

	if res.Status != api.StatusFailed || !strings.Contains(res.Error, "artifact has no compose.yaml") {
		t.Fatalf("result %+v", res)
	}
	if got := rep.outline(); !equal(got, []string{"precheck:succeeded", "download:succeeded", "unpack:failed"}) {
		t.Fatalf("stages %v", got)
	}
	if left := listDir(t, filepath.Join(appDir, "releases")); len(left) != 0 {
		t.Fatalf("staging dir left behind: %v", left)
	}
	if left := listDir(t, filepath.Join(appDir, "incoming")); len(left) != 0 {
		t.Fatalf("partial download left behind: %v", left)
	}
}

func TestRunFailsAtPrecheckWhenEnvFileIsMissing(t *testing.T) {
	e, _ := newAppDir(t)
	recipe := dockerRecipe()
	recipe.EnvFiles = []string{filepath.Join(e.opt.SecretsDir, "missing.env")}
	job := newJob(testVersion, jarArtifact(t, []byte("fake jar"), nil), recipe)
	e.opt.Open = serve(map[string][]byte{job.Artifact.ID: {}})

	rep := &recordingReporter{}
	res := e.Run(context.Background(), job, rep)

	if res.Status != api.StatusFailed || !strings.Contains(res.Error, "precheck: env file") || !strings.Contains(res.Error, "missing.env") {
		t.Fatalf("result %+v", res)
	}
	if got := rep.outline(); !equal(got, []string{"precheck:failed"}) {
		t.Fatalf("stages %v", got)
	}
}

func TestRunFailsAtPrecheckWhenJavaIsMissing(t *testing.T) {
	e, _ := newAppDir(t)
	e.opt.JavaBin = "no-such-java-binary"
	job := newJob(testVersion, jarArtifact(t, []byte("fake jar"), nil), processRecipe(18099, 1))
	e.opt.Open = serve(map[string][]byte{job.Artifact.ID: {}})

	res := e.Run(context.Background(), job, &recordingReporter{})
	if res.Status != api.StatusFailed || !strings.Contains(res.Error, "java (no-such-java-binary) not found") {
		t.Fatalf("result %+v", res)
	}
}

func TestUnpackKeepsReleaseWhenTheSameArtifactIsDeployedAgain(t *testing.T) {
	e, appDir := newAppDir(t)
	data := jarArtifact(t, []byte("fake jar"), nil)
	other := jarArtifact(t, []byte("another jar"), nil)
	incoming := filepath.Join(appDir, "incoming")
	os.MkdirAll(incoming, 0o755)

	unpack := func(id string, data []byte) (*api.Job, error) {
		t.Helper()
		os.WriteFile(filepath.Join(incoming, id+".part"), data, 0o644)
		job := newJob(testVersion, data, processRecipe(18099, 1))
		st := &runState{job: job, appDir: appDir, rep: &recordingReporter{}, part: filepath.Join(incoming, id+".part")}
		_, err := e.unpack(context.Background(), st)
		return job, err
	}

	if _, err := unpack("job-a", data); err != nil {
		t.Fatal(err)
	}
	release := filepath.Join(appDir, "releases", testVersion)
	first, err := unpack("job-b", data)
	if err != nil {
		t.Fatal(err)
	}
	probe := filepath.Join(release, "touched-by-operator.txt")
	os.WriteFile(probe, []byte("keep me"), 0o644)

	// 同一制品再次部署：目录可能正在被使用，原样保留
	if _, err := unpack("job-c", data); err != nil {
		t.Fatal(err)
	}
	if !fileExists(probe) {
		t.Fatal("release dir was replaced although the artifact was unchanged")
	}

	// 同版本号但内容不同：必须替换，否则跑的不是面板指定的制品
	second, err := unpack("job-d", other)
	if err != nil {
		t.Fatal(err)
	}
	if fileExists(probe) {
		t.Fatal("release dir was not replaced although the artifact changed")
	}
	marker, err := os.ReadFile(filepath.Join(release, artifact.Marker))
	if err != nil || strings.TrimSpace(string(marker)) != second.Artifact.SHA256 || first.Artifact.SHA256 == second.Artifact.SHA256 {
		t.Fatalf("marker %q err=%v", marker, err)
	}
	if !fileExists(filepath.Join(release, "app.jar")) {
		t.Fatal("release content missing")
	}
	if left := listDir(t, incoming); len(left) != 0 {
		t.Fatalf("partial downloads left behind: %v", left)
	}
}

func makeReleases(t *testing.T, releases string, versions []string) {
	t.Helper()
	base := time.Now().Add(-time.Hour)
	for i, v := range versions {
		dir := filepath.Join(releases, v)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		mtime := base.Add(time.Duration(i) * time.Minute)
		if err := os.Chtimes(dir, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCleanupKeepsNewReleaseAnchorAndNewest(t *testing.T) {
	e, appDir := newAppDir(t)
	releases := filepath.Join(appDir, "releases")
	makeReleases(t, releases, []string{"1.0.0", "1.0.1", "1.0.2", "1.0.3", "1.0.4", "1.0.5", "1.0.6"})
	os.MkdirAll(filepath.Join(releases, ".staging-1.0.6.job-0007"), 0o755)
	incoming := filepath.Join(appDir, "incoming")
	os.MkdirAll(incoming, 0o755)
	os.WriteFile(filepath.Join(incoming, "job-0007.part"), []byte("stale"), 0o644)

	recipe := dockerRecipe()
	recipe.RetainReleases = 2
	st := &runState{job: newJob("1.0.6", []byte("x"), recipe), appDir: appDir, anchor: filepath.Join(releases, "1.0.3"), rep: &recordingReporter{}}
	msg, err := e.cleanup(context.Background(), st)
	if err != nil {
		t.Fatal(err)
	}
	// 保留：本次部署的 1.0.6、最近的 1.0.5、回滚锚点 1.0.3
	if got := listDir(t, releases); !equal(got, []string{"1.0.3", "1.0.5", "1.0.6"}) {
		t.Fatalf("releases left: %v", got)
	}
	if left := listDir(t, incoming); len(left) != 0 {
		t.Fatalf("incoming not cleared: %v", left)
	}
	if msg != "3 releases kept, 4 removed" {
		t.Fatalf("message %q", msg)
	}
}

func TestCleanupNeverRemovesTheVersionJustDeployed(t *testing.T) {
	e, appDir := newAppDir(t)
	releases := filepath.Join(appDir, "releases")
	makeReleases(t, releases, []string{"0.9.0", "1.0.0", "1.0.1", "1.0.2", "1.0.3", "1.0.4"})

	// 重新部署的 0.9.0 修改时间最早：不能因为排在后面被清掉
	recipe := dockerRecipe()
	recipe.RetainReleases = 2
	st := &runState{job: newJob("0.9.0", []byte("x"), recipe), appDir: appDir, anchor: filepath.Join(releases, "1.0.4"), rep: &recordingReporter{}}
	msg, err := e.cleanup(context.Background(), st)
	if err != nil {
		t.Fatal(err)
	}
	if got := listDir(t, releases); !equal(got, []string{"0.9.0", "1.0.3", "1.0.4"}) {
		t.Fatalf("releases left: %v", got)
	}
	if msg != "3 releases kept, 3 removed" {
		t.Fatalf("message %q", msg)
	}
}

func TestChildEnv(t *testing.T) {
	cur := t.TempDir()
	os.WriteFile(filepath.Join(cur, artifact.EnvFile), []byte("A=1\nJVM_OPTS=-Xmx64m -Xss1m\n"), 0o644)
	secretsDir := t.TempDir()
	secret := filepath.Join(secretsDir, "demo.env")
	os.WriteFile(secret, []byte("A=2\nDB_PASSWORD=hunter2\n"), 0o644)

	env, secrets, err := childEnv(cur, []string{secret}, nil)
	if err != nil || !equal(env, []string{"A=2", "DB_PASSWORD=hunter2", "JVM_OPTS=-Xmx64m -Xss1m"}) {
		t.Fatalf("env %v secrets %v err=%v", env, secrets, err)
	}
	// env_files 里的每个取值都按密钥处理，日志里会被打码
	if !equal(secrets, []string{"2", "hunter2"}) {
		t.Fatalf("secrets %v", secrets)
	}
	if got := jvmOpts(env); !equal(got, []string{"-Xmx64m", "-Xss1m"}) {
		t.Fatalf("jvmOpts %v", got)
	}

	// recipe.env 覆盖 run.env，env_files 又覆盖 recipe.env；只有 env_files 的值视为密钥
	taskEnv := map[string]string{"A": "3", "B": "task-visible", "JVM_OPTS": "-Xmx32m -Dflag=on"}
	env, secrets, err = childEnv(cur, []string{secret}, taskEnv)
	if err != nil || !equal(env, []string{"A=2", "B=task-visible", "DB_PASSWORD=hunter2", "JVM_OPTS=-Xmx32m -Dflag=on"}) {
		t.Fatalf("task env merge %v secrets %v err=%v", env, secrets, err)
	}
	if !equal(secrets, []string{"2", "hunter2"}) {
		t.Fatalf("recipe.env values must not be treated as secrets: %v", secrets)
	}
	if got := jvmOpts(env); !equal(got, []string{"-Xmx32m", "-Dflag=on"}) {
		t.Fatalf("jvmOpts from recipe.env %v", got)
	}

	// 制品可以不带 run.env，只靠 recipe.env / env_files 也能启动
	os.Remove(filepath.Join(cur, artifact.EnvFile))
	env, _, err = childEnv(cur, []string{secret}, nil)
	if err != nil || !equal(env, []string{"A=2", "DB_PASSWORD=hunter2"}) {
		t.Fatalf("env %v err=%v", env, err)
	}

	// env_files 是部署声明的一部分，缺失即失败
	if _, _, err = childEnv(cur, []string{filepath.Join(secretsDir, "missing.env")}, nil); err == nil {
		t.Fatal("missing env file must fail")
	}
}

func TestRedactHidesSecretValues(t *testing.T) {
	st := &runState{secrets: []string{"hunter2", "ab"}}
	if got := st.redact("DB_PASSWORD=hunter2 user=ab"); got != "DB_PASSWORD=*** user=ab" {
		t.Fatalf("got %q", got)
	}
}

func TestCheckSecretFile(t *testing.T) {
	dir := t.TempDir()
	inside := filepath.Join(dir, "demo.env")
	os.WriteFile(inside, []byte("A=1\n"), 0o644)
	outside := filepath.Join(t.TempDir(), "other.env")
	os.WriteFile(outside, []byte("A=1\n"), 0o644)

	if err := checkSecretFile(dir, inside); err != nil {
		t.Fatalf("inside: %v", err)
	}
	if err := checkSecretFile("", outside); err != nil {
		t.Fatalf("no secrets dir configured: %v", err)
	}
	if err := checkSecretFile(dir, outside); err == nil || !strings.Contains(err.Error(), "outside the secrets dir") {
		t.Fatalf("outside: %v", err)
	}
	if err := checkSecretFile(dir, filepath.Join(dir, "missing.env")); err == nil {
		t.Fatal("missing file must fail")
	}
}

func TestStopIgnoresPidTakenByAnotherProcess(t *testing.T) {
	if runtime.GOOS != "windows" {
		if _, err := os.Stat("/proc/self/cmdline"); err != nil {
			t.Skip("cannot verify process identity without /proc")
		}
	}
	e, appDir := newAppDir(t)
	pid := pidFile(appDir)
	os.MkdirAll(filepath.Dir(pid), 0o755)
	// pid 文件里记的是别的进程（这里是测试进程自己）：不能杀，也不算错
	os.WriteFile(pid, []byte(strconv.Itoa(os.Getpid())+"\n"), 0o644)

	job := &api.Job{App: testApp, Recipe: processRecipe(18099, 1)}
	if err := e.Stop(context.Background(), job); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if fileExists(pid) {
		t.Fatal("stale pid file was not removed")
	}
}

func TestFullPipelineDeploysUpgradesAndRollsBack(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a real java process")
	}
	jar := readMockJar(t)
	if _, err := exec.LookPath("java"); err != nil {
		t.Skip("java not in PATH")
	}

	port := freePort(t)
	root := t.TempDir()
	recipe := processRecipe(port, 3)
	e := New(Options{AppsRoot: filepath.Join(root, "apps"), SecretsDir: filepath.Join(root, "secrets"), JavaBin: "java", JobTimeout: time.Minute}, quiet)
	bodies := map[string][]byte{}
	e.opt.Open = serve(bodies)
	base := map[string]string{"APP_PORT": strconv.Itoa(port)}
	add := func(version string, jarBytes []byte, kv ...string) *api.Job {
		data := jarArtifact(t, jarBytes, merge(base, kv...))
		job := newJob(version, data, recipe)
		bodies[job.Artifact.ID] = data
		return job
	}
	appDir := filepath.Join(root, "apps", testApp)
	url := fmt.Sprintf("http://127.0.0.1:%d/", port)
	t.Cleanup(func() { _ = e.Stop(context.Background(), &api.Job{App: testApp, Recipe: recipe}) })

	serving := func(version string) {
		t.Helper()
		if body, ok := getBody(url); !ok || !strings.Contains(body, `"version":"`+version+`"`) {
			t.Fatalf("app should report version %s, got %q", version, body)
		}
	}
	run := func(name string, job *api.Job) (api.CompleteRequest, *recordingReporter) {
		t.Helper()
		rep := &recordingReporter{}
		res := e.Run(context.Background(), job, rep)
		t.Logf("%s: status=%s error=%q rollback=%+v stages=%v", name, res.Status, res.Error, res.Rollback, rep.outline())
		return res, rep
	}

	// 首次部署就是坏包：没有可回滚的版本，只把起不来的应用停掉
	res, rep := run("broken first deploy", add("0.9.0", []byte("this is not a jar")))
	if res.Status != api.StatusFailed || !strings.Contains(res.Error, "healthcheck:") {
		t.Fatalf("broken first deploy: %+v", res)
	}
	if res.Rollback == nil || res.Rollback.Performed {
		t.Fatalf("first deploy has nothing to roll back to: %+v", res.Rollback)
	}
	if got := rep.outline(); !equal(got, []string{"precheck:succeeded", "download:succeeded", "unpack:succeeded", "switch:succeeded",
		"reload:succeeded", "healthcheck:failed", "rollback:failed"}) {
		t.Fatalf("stages %v", got)
	}
	if fileExists(pidFile(appDir)) {
		t.Fatal("failed first deploy left the app marked as running")
	}

	// 正常版本
	good := add("1.0.0", jar, "APP_VERSION", "1.0.0")
	res, rep = run("first good deploy", good)
	if res.Status != api.StatusSucceeded || !strings.Contains(res.Summary, "deployed") {
		t.Fatalf("good deploy: %+v", res)
	}
	if got := rep.outline(); !equal(got, []string{"precheck:succeeded", "download:succeeded", "unpack:succeeded", "switch:succeeded",
		"reload:succeeded", "healthcheck:succeeded", "cleanup:succeeded"}) {
		t.Fatalf("stages %v", got)
	}
	if v, err := e.CurrentVersion(testApp); err != nil || v != "1.0.0" {
		t.Fatalf("current = %q %v", v, err)
	}
	serving("1.0.0")
	if marker, err := os.ReadFile(filepath.Join(appDir, "releases", "1.0.0", artifact.Marker)); err != nil ||
		strings.TrimSpace(string(marker)) != good.Artifact.SHA256 {
		t.Fatalf("marker %q err=%v", marker, err)
	}
	if left := listDir(t, filepath.Join(appDir, "incoming")); len(left) != 0 {
		t.Fatalf("incoming not cleared: %v", left)
	}

	// 坏版本：健康检查一直 503，自动回滚到 1.0.0
	res, rep = run("bad upgrade", add("1.0.1", jar, "APP_VERSION", "1.0.1", "APP_HEALTH_STATUS", "503"))
	if res.Status != api.StatusFailed || !strings.Contains(res.Error, "healthcheck:") || !strings.Contains(res.Error, "503") {
		t.Fatalf("bad upgrade: %+v", res)
	}
	if res.Rollback == nil || !res.Rollback.Performed || !res.Rollback.Healthy || res.Rollback.Version != "1.0.0" {
		t.Fatalf("rollback info %+v", res.Rollback)
	}
	if got := rep.outline(); !equal(got, []string{"precheck:succeeded", "download:succeeded", "unpack:succeeded", "switch:succeeded",
		"reload:succeeded", "healthcheck:failed", "rollback:succeeded"}) {
		t.Fatalf("stages %v", got)
	}
	if v, err := e.CurrentVersion(testApp); err != nil || v != "1.0.0" {
		t.Fatalf("current after rollback = %q %v", v, err)
	}
	serving("1.0.0")

	// 切换之前就失败：不影响正在运行的版本，也没有回滚
	corrupt := add("1.0.2", jar, "APP_VERSION", "1.0.2")
	bodies[corrupt.Artifact.ID][len(bodies[corrupt.Artifact.ID])-1] ^= 0xff
	res, rep = run("corrupted download", corrupt)
	if res.Status != api.StatusFailed || !strings.Contains(res.Error, "sha256 mismatch") || res.Rollback != nil {
		t.Fatalf("corrupted download: %+v", res)
	}
	if got := rep.outline(); !equal(got, []string{"precheck:succeeded", "download:failed"}) {
		t.Fatalf("stages %v", got)
	}
	if v, err := e.CurrentVersion(testApp); err != nil || v != "1.0.0" {
		t.Fatalf("current = %q %v", v, err)
	}
	serving("1.0.0")

	// 停止：进程结束、端口释放、pid 文件清掉
	if err := e.Stop(context.Background(), &api.Job{App: testApp, Recipe: recipe}); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if fileExists(pidFile(appDir)) {
		t.Fatal("pid file was not removed")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, ok := getBody(url); !ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("app still answers after Stop")
		}
		time.Sleep(100 * time.Millisecond)
	}
}
