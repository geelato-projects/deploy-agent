// Package main 是部署 Agent 的入口。
//
// 用法：
//
//	deploy-agent demo                   在本机跑一遍部署最小闭环
//	deploy-agent serve --config FILE    连接控制面板，常驻运行
//	deploy-agent jobs list | show ID    查看本地任务记录
//	deploy-agent pack --jar X.jar ...   把 jar 打成制品
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/geelato/deploy-agent/internal/deploy/api"
	"github.com/geelato/deploy-agent/internal/deploy/artifact"
	"github.com/geelato/deploy-agent/internal/deploy/config"
	"github.com/geelato/deploy-agent/internal/deploy/debugrun"
	"github.com/geelato/deploy-agent/internal/deploy/executor"
	"github.com/geelato/deploy-agent/internal/deploy/logging"
	"github.com/geelato/deploy-agent/internal/deploy/mockpanel"
	"github.com/geelato/deploy-agent/internal/deploy/poller"
	"github.com/geelato/deploy-agent/internal/deploy/store"
	"github.com/geelato/deploy-agent/internal/version"
)

const (
	demoApp         = "mock-app"
	demoEnrollToken = "demo-enroll-token"
	demoMarker      = ".geelato-demo"
)

var demoVersions = []struct {
	version string
	env     map[string]string
	note    string
}{
	{version: "1.0.0", env: map[string]string{"APP_VERSION": "1.0.0"}, note: "首次部署"},
	{version: "1.0.1", env: map[string]string{"APP_VERSION": "1.0.1"}, note: "升级"},
	{version: "1.0.2", env: map[string]string{"APP_VERSION": "1.0.2", "APP_HEALTH_STATUS": "503"},
		note: "坏版本：健康检查返回 503，预期失败并自动回滚"},
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "demo":
		err = runDemo(os.Args[2:])
	case "serve":
		err = runServe(os.Args[2:])
	case "debug":
		err = runDebug(os.Args[2:])
	case "jobs":
		err = runJobs(os.Args[2:])
	case "pack":
		err = runPack(os.Args[2:])
	case "help", "-h", "--help":
		usage()
		return
	default:
		fmt.Fprintf(os.Stderr, "未知命令 %q\n\n", os.Args[1])
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Printf(`部署 Agent（版本 %s）

用法:
  deploy-agent demo  [--workdir DIR] [--addr HOST:PORT] [--mock-jar FILE] [--app-port PORT]
                     在本机跑一遍部署最小闭环：mock 面板 + Agent + 三个版本的模拟 jar
  deploy-agent serve [--config FILE]
                     连接控制面板，常驻运行（默认优先读取 /etc/geelato/agent.yaml）
  deploy-agent debug --dir DIR [--config FILE]
                     调试模式：执行任务目录里的 job.json，写出 agent.log/task.log/result.json
                     （跳过签名、过期时间与角色限制；不连接面板、不写生产任务库）
  deploy-agent jobs  [--config FILE | --data-dir DIR] list | show <job-id>
                     查看本地任务记录
  deploy-agent pack  --jar FILE --app NAME --version VER [--env KEY=VALUE ...] [--out DIR]
                     把 jar 打成制品
`, version.Version)
}

// ---------- serve ----------

const defaultInstalledConfigPath = "/etc/geelato/agent.yaml"

func resolveServeConfigPath(flagValue string) string {
	if flagValue != "" {
		return flagValue
	}
	if _, err := os.Stat(defaultInstalledConfigPath); err == nil {
		return defaultInstalledConfigPath
	}
	return "configs/deploy-agent.yaml"
}

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	configPath := fs.String("config", "", "配置文件路径（默认优先 /etc/geelato/agent.yaml，其次 configs/deploy-agent.yaml）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	path := resolveServeConfigPath(*configPath)

	cfg, err := config.Load(path)
	if err != nil {
		return err
	}
	log, closeLog, err := newLogger(cfg.Logging)
	if err != nil {
		return err
	}
	defer closeLog()
	log.Info("starting deploy agent", "version", version.Version, "build_time", version.BuildTime, "config", path,
		"log_level", cfg.Logging.Level, "log_file", cfg.Logging.File)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	agent, err := poller.New(cfg, poller.Options{}, log)
	if err != nil {
		return err
	}
	defer agent.Close()
	return agent.Run(ctx)
}

// ---------- debug ----------

// runDebug 以调试模式执行指定目录里的 job.json：
// 跳过签名/过期时间/角色限制，不连接面板，不写生产本地库与身份文件。
func runDebug(args []string) error {
	fs := flag.NewFlagSet("debug", flag.ContinueOnError)
	configPath := fs.String("config", "", "配置文件路径（默认优先 /etc/geelato/agent.yaml，其次 configs/deploy-agent.yaml）")
	dir := fs.String("dir", "", "任务目录（必填，目录内需要预先放置 job.json）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*dir) == "" {
		return errors.New("debug 模式必须用 --dir 指定任务目录")
	}
	absDir, err := filepath.Abs(*dir)
	if err != nil {
		return err
	}
	path := resolveServeConfigPath(*configPath)
	cfg, err := config.Load(path)
	if err != nil {
		return err
	}
	log, closeLog, err := newLogger(cfg.Logging)
	if err != nil {
		return err
	}
	defer closeLog()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	res, err := debugrun.Run(ctx, cfg, absDir, log)
	if err != nil {
		return err
	}
	fmt.Printf("任务目录: %s\n", absDir)
	fmt.Printf("任务:     %s\n", jobIDFromDebugDir(absDir))
	fmt.Printf("状态:     %s\n", res.Status)
	if res.Summary != "" {
		fmt.Printf("摘要:     %s\n", res.Summary)
	}
	if res.Error != "" {
		fmt.Printf("错误:     %s\n", res.Error)
	}
	fmt.Printf("日志:     %s, %s\n", filepath.Join(absDir, "agent.log"), filepath.Join(absDir, "task.log"))
	fmt.Printf("结果:     %s\n", filepath.Join(absDir, "result.json"))
	if res.Status != api.StatusSucceeded {
		return fmt.Errorf("debug 任务执行失败: %s", res.Error)
	}
	return nil
}

// jobIDFromDebugDir 仅用于终端展示：优先从 result 目录的 job.json 里读任务 ID
func jobIDFromDebugDir(dir string) string {
	raw, err := os.ReadFile(filepath.Join(dir, "job.json"))
	if err != nil {
		return "-"
	}
	var j struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(raw, &j) != nil || j.ID == "" {
		return "-"
	}
	return j.ID
}

// ---------- demo ----------

// runDemo 在同一个进程里启动 mock 面板与 Agent，依次部署三个版本：成功、升级、失败回滚。
func runDemo(args []string) error {
	fs := flag.NewFlagSet("demo", flag.ContinueOnError)
	workdir := fs.String("workdir", ".run/demo", "demo 的工作目录（内容会被重置）")
	addr := fs.String("addr", "127.0.0.1:18090", "mock 面板监听地址")
	jarPath := fs.String("mock-jar", "internal/deploy/testdata/mock-app/app.jar", "模拟 jar 的路径")
	appPort := fs.Int("app-port", 18091, "模拟应用的监听端口")
	keepApp := fs.Bool("keep-app", false, "退出时不停止模拟应用")
	exitAfter := fs.Duration("exit-after", 0, "结果出来后运行多久自动退出（如 30s），0 表示等到 Ctrl+C")
	if err := fs.Parse(args); err != nil {
		return err
	}

	log := slog.New(stageHandler{slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})})
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	root, err := filepath.Abs(*workdir)
	if err != nil {
		return err
	}
	if err := resetDemoDir(root); err != nil {
		return err
	}
	jar, err := os.ReadFile(*jarPath)
	if err != nil {
		return fmt.Errorf("读取模拟 jar: %w（可在 internal/deploy/testdata/mock-app 下执行 build.sh 生成）", err)
	}
	artifacts := filepath.Join(root, "artifacts")
	if err := os.MkdirAll(artifacts, 0o755); err != nil {
		return err
	}
	for _, v := range demoVersions {
		env := map[string]string{"APP_PORT": strconv.Itoa(*appPort)}
		for k, val := range v.env {
			env[k] = val
		}
		var buf bytes.Buffer
		if err := artifact.Pack(&buf, artifact.JarFiles(jar, env)); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(artifacts, artifact.FileName(demoApp, v.version)), buf.Bytes(), 0o644); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(root, demoMarker), []byte("geelato deploy-agent demo workdir\n"), 0o644); err != nil {
		return err
	}

	panel, err := mockpanel.New(mockpanel.Options{
		Addr:            *addr,
		ArtifactDir:     artifacts,
		KeyDir:          filepath.Join(root, "panel"),
		EnrollmentToken: demoEnrollToken,
		LeaseTTL:        30 * time.Second,
		JobTTL:          5 * time.Minute,
		HeartbeatSec:    5,
	}, log)
	if err != nil {
		return err
	}
	if err := panel.Start(); err != nil {
		return err
	}
	defer panel.Close()

	cfg := demoConfig(root)
	cfg.Panel.URL = panel.URL()
	if err := cfg.Validate(); err != nil {
		return err
	}
	agent, err := poller.New(&cfg, poller.Options{}, log)
	if err != nil {
		return err
	}
	runDone := make(chan struct{})
	var runErr error
	go func() {
		defer close(runDone)
		runErr = agent.Run(ctx)
	}()
	// 必须先让 Agent 真正退出，再关它的本地库与面板
	shutdown := func() error {
		stop()
		<-runDone
		return runErr
	}

	regCtx, cancelReg := context.WithTimeout(ctx, 15*time.Second)
	err = waitUntil(regCtx, func() bool { return len(panel.Nodes()) > 0 })
	cancelReg()
	if err != nil {
		if rerr := shutdown(); rerr != nil {
			err = rerr
		}
		agent.Close()
		return fmt.Errorf("Agent 没能注册到 mock 面板: %w", err)
	}

	fmt.Printf("\nmock 面板: %s    模拟应用: http://127.0.0.1:%d    工作目录: %s\n", panel.URL(), *appPort, filepath.ToSlash(root))
	fmt.Println("依次部署三个版本，Agent 的每个阶段都会打印出来：")
	var results []mockpanel.JobView
	for _, v := range demoVersions {
		jobCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		id, err := panel.CreateJob(demoApp, v.version)
		if err == nil {
			fmt.Printf("\n==> %s：部署 %s %s（任务 %s）\n", v.note, demoApp, v.version, id)
			var view mockpanel.JobView
			view, err = waitJob(jobCtx, panel, id)
			results = append(results, view)
		}
		cancel()
		if err != nil {
			if rerr := shutdown(); rerr != nil {
				err = rerr
			}
			agent.Close()
			return fmt.Errorf("等待任务结束: %w", err)
		}
	}
	// 运维任务示例：同一 Agent 也可以执行运维工具（显式指定工具，无需 LLM）
	if opsID, err := panel.CreateOpsJob(api.OpsTask{
		Mode:   api.OpsModeTool,
		Tool:   "disk_usage_check",
		Params: map[string]any{"path": root, "top": 5},
	}); err == nil {
		fmt.Printf("\n==> 运维任务：检查 %s 的磁盘占用（任务 %s）\n", root, opsID)
		opsCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		view, werr := waitJob(opsCtx, panel, opsID)
		cancel()
		if werr != nil {
			log.Warn("wait ops job failed", "job", opsID, "err", werr)
		} else {
			results = append(results, view)
		}
	} else {
		log.Warn("create ops job failed", "err", err)
	}
	printSummary(results, panel.URL(), *appPort, root)

	fmt.Println("\n按 Ctrl+C 结束 demo（会停止模拟应用）")
	if *exitAfter > 0 {
		fmt.Printf("%s 后自动退出\n", *exitAfter)
	}
	waitExit(ctx, *exitAfter)
	if err := shutdown(); err != nil {
		agent.Close()
		return err
	}
	if !*keepApp {
		fmt.Println("正在停止模拟应用 ...")
		if recipe, ok := panel.Recipe(demoApp, demoVersions[0].version); ok {
			if err := agent.StopApp(context.Background(), demoApp, recipe); err != nil {
				log.Warn("stop mock app failed", "err", err)
			}
		}
	}
	return agent.Close()
}

// waitExit 等 demo 结束：收到退出信号或到了自动退出时间。Agent 自己退出时也会触发。
func waitExit(ctx context.Context, exitAfter time.Duration) {
	if exitAfter <= 0 {
		<-ctx.Done()
		return
	}
	timer := time.NewTimer(exitAfter)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

// resetDemoDir 重置 demo 工作目录。目录非空且没有标记文件时拒绝操作，避免误删用户数据。
func resetDemoDir(root string) error {
	marker := filepath.Join(root, demoMarker)
	if _, err := os.Stat(marker); err == nil {
		// 上一轮异常退出可能留下应用进程：先停掉，再清目录
		stopper := executor.New(executor.Options{AppsRoot: filepath.Join(root, "apps"), JavaBin: "java"}, nil)
		job := &api.Job{App: demoApp, Recipe: mockpanel.DefaultRecipe(0)}
		if err := stopper.Stop(context.Background(), job); err != nil {
			slog.Default().Warn("stop leftover mock app failed", "err", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	} else if entries, rerr := os.ReadDir(root); rerr == nil && len(entries) > 0 {
		return fmt.Errorf("%s 不是空目录且没有 %s 标记，为避免误删请换一个 --workdir", root, demoMarker)
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}
	for _, d := range []string{"artifacts", "apps", "data", "panel"} {
		if err := os.RemoveAll(filepath.Join(root, d)); err != nil {
			return err
		}
	}
	return nil
}

// demoConfig 本机试跑用的参数：间隔短，便于观察
func demoConfig(root string) config.Config {
	cfg := config.Default()
	cfg.Agent.Roles = []string{config.RoleDeploy, config.RoleOps}
	cfg.Panel.EnrollmentToken = demoEnrollToken
	cfg.Paths.DataDir = filepath.Join(root, "data")
	cfg.Paths.AppsRoot = filepath.Join(root, "apps")
	cfg.Paths.SecretsDir = filepath.Join(root, "secrets")
	cfg.Runtime.HeartbeatIntervalSec = 5
	cfg.Runtime.ClaimHoldSec = 5
	cfg.Runtime.LeaseTTLSec = 30
	cfg.Runtime.LeaseRenewSec = 10
	cfg.Runtime.JobTimeoutSec = 90
	cfg.Ops.Safety.WhitelistPaths = []string{root}
	cfg.Ops.PollIntervalSec = 1
	return cfg
}

// stageHandler 把 Agent 的阶段事件排成一行短文本，其余日志原样输出
type stageHandler struct{ slog.Handler }

func (h stageHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.Handler.Enabled(ctx, level)
}
func (h stageHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return stageHandler{h.Handler.WithAttrs(attrs)}
}
func (h stageHandler) WithGroup(name string) slog.Handler {
	return stageHandler{h.Handler.WithGroup(name)}
}

func (h stageHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Message != "stage" {
		return h.Handler.Handle(ctx, r)
	}
	var stage, status, message string
	r.Attrs(func(a slog.Attr) bool {
		switch a.Key {
		case "stage":
			stage = a.Value.String()
		case "status":
			status = a.Value.String()
		case "message":
			message = a.Value.String()
		}
		return true
	})
	if status == api.EventStarted {
		return nil // 开始事件不打，结果那一行已经够了
	}
	mark := "OK "
	if status == api.EventFailed {
		mark = "ERR"
	}
	fmt.Printf("    %s %-11s %s\n", mark, stage, message)
	return nil
}

// waitUntil 每 200ms 检查一次条件，直到成立或 ctx 结束
func waitUntil(ctx context.Context, cond func() bool) error {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for !cond() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	return nil
}

// waitJob 等任务进入终态，超时由 ctx 控制
func waitJob(ctx context.Context, panel *mockpanel.Panel, id string) (mockpanel.JobView, error) {
	err := waitUntil(ctx, func() bool {
		v, ok := panel.Job(id)
		return ok && v.Status != mockpanel.StatusPending && v.Status != mockpanel.StatusClaimed && v.Status != mockpanel.StatusRunning
	})
	v, _ := panel.Job(id)
	return v, err
}

func printSummary(results []mockpanel.JobView, panelURL string, appPort int, root string) {
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "任务\t类型\t版本\t状态\t摘要\t")
	for _, v := range results {
		version := v.Version
		if v.Type == api.TypeOps {
			if v.Ops != nil && v.Ops.Tool != "" {
				version = "tool:" + v.Ops.Tool
			} else {
				version = "ops"
			}
		}
		summary := v.Summary
		if v.Type == api.TypeDeploy {
			if v.Rollback != nil && v.Rollback.Performed {
				summary = "rolled back → " + v.Rollback.Version
			}
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t\n", v.ID, v.Type, version, v.Status, summary)
	}
	w.Flush()

	fmt.Printf("\n当前运行的应用: ")
	var live string
	if resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/", appPort)); err == nil {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		live = strings.TrimSpace(string(body))
	}
	fmt.Println(live)

	last := results[len(results)-1].ID
	fmt.Printf(`
查看任务结果:
  curl -s %s/api/panel/v1/deployments
  curl -s %s/api/panel/v1/deployments/%s
  curl -s %s/api/panel/v1/deployments/%s/logs
  curl -s %s/api/panel/v1/nodes

再部署一次（版本可换）:
  curl -s -X POST %s/api/panel/v1/deployments -H "Content-Type: application/json" -d '{"app":"%s","version":"1.0.0"}'

查看本地记录:
  go run ./cmd/deploy-agent jobs --data-dir %s list
`, panelURL, panelURL, last, panelURL, last, panelURL, panelURL, demoApp, filepath.ToSlash(root))
}

// ---------- jobs ----------

func runJobs(args []string) error {
	fs := flag.NewFlagSet("jobs", flag.ContinueOnError)
	configPath := fs.String("config", "", "配置文件路径，数据目录取自配置")
	dataDir := fs.String("data-dir", "", "数据目录（与 --config 二选一）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	dir := *dataDir
	if dir == "" {
		if *configPath == "" {
			return errors.New("请用 --config 或 --data-dir 指定数据目录的位置")
		}
		cfg, err := config.Load(*configPath)
		if err != nil {
			return err
		}
		dir = cfg.Paths.DataDir
	}
	st, err := store.Open(filepath.Join(dir, "deploy.db"), nil)
	if err != nil {
		return err
	}
	defer st.Close()

	rest := fs.Args()
	if len(rest) == 0 {
		return errors.New("用法: deploy-agent jobs [--config FILE | --data-dir DIR] list | show <job-id>")
	}
	switch rest[0] {
	case "list":
		rows, err := st.List()
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			fmt.Println("没有任务记录")
			return nil
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "任务\t类型\t应用\t版本\t状态\t结束时间\t")
		for _, r := range rows {
			finished := "-"
			if r.FinishedAt > 0 {
				finished = time.UnixMilli(r.FinishedAt).Format("15:04:05")
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t\n", r.JobID, r.Type, r.App, r.Version, r.Status, finished)
		}
		w.Flush()
	case "show":
		if len(rest) < 2 {
			return errors.New("用法: deploy-agent jobs ... show <job-id>")
		}
		row, err := st.Get(rest[1])
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("没有任务 %s 的记录", rest[1])
		}
		if err != nil {
			return err
		}
		fmt.Printf("任务:     %s\n类型:     %s\n应用:     %s %s\n状态:     %s\n", row.JobID, row.Type, row.App, row.Version, row.Status)
		if row.Result != nil {
			if row.Result.Summary != "" {
				fmt.Printf("摘要:     %s\n", row.Result.Summary)
			}
			if row.Result.Error != "" {
				fmt.Printf("错误:     %s\n", row.Result.Error)
			}
		}
		lines, err := st.Logs(rest[1], 50)
		if err != nil {
			return err
		}
		fmt.Printf("日志（最近 %d 行）:\n", len(lines))
		for _, l := range lines {
			fmt.Printf("  %s  %s\n", time.UnixMilli(l.Ts).Format("15:04:05.000"), l.Line)
		}
	default:
		return fmt.Errorf("未知的 jobs 子命令 %q", rest[0])
	}
	return nil
}

// ---------- pack ----------

type kvList []string

func (k *kvList) String() string     { return strings.Join(*k, ", ") }
func (k *kvList) Set(v string) error { *k = append(*k, v); return nil }

func runPack(args []string) error {
	fs := flag.NewFlagSet("pack", flag.ContinueOnError)
	jarPath := fs.String("jar", "", "jar 文件路径（必填）")
	app := fs.String("app", "", "应用名（必填）")
	ver := fs.String("version", "", "版本号（必填）")
	out := fs.String("out", ".", "输出目录")
	var envs kvList
	fs.Var(&envs, "env", "写进 run.env 的变量 KEY=VALUE，可重复")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *jarPath == "" || *app == "" || *ver == "" {
		return errors.New("--jar、--app、--version 都是必填")
	}
	if err := api.ValidateName(*app, "app"); err != nil {
		return err
	}
	if err := api.ValidateName(*ver, "version"); err != nil {
		return err
	}
	jar, err := os.ReadFile(*jarPath)
	if err != nil {
		return err
	}
	kv, err := artifact.ParseEnv([]byte(strings.Join(envs, "\n")))
	if err != nil {
		return err
	}
	env := map[string]string{}
	for _, e := range kv {
		env[e.Key] = e.Value
	}
	var buf bytes.Buffer
	if err := artifact.Pack(&buf, artifact.JarFiles(jar, env)); err != nil {
		return err
	}
	if err := os.MkdirAll(*out, 0o755); err != nil {
		return err
	}
	target := filepath.Join(*out, artifact.FileName(*app, *ver))
	if err := os.WriteFile(target, buf.Bytes(), 0o644); err != nil {
		return err
	}
	sum := sha256.Sum256(buf.Bytes())
	fmt.Printf("制品:   %s\n大小:   %d bytes\nsha256: %s\n", target, buf.Len(), hex.EncodeToString(sum[:]))
	return nil
}

// ---------- 通用 ----------

func newLogger(cfg config.LoggingConfig) (*slog.Logger, func() error, error) {
	lvl := slog.LevelInfo
	if strings.EqualFold(cfg.Level, "debug") {
		lvl = slog.LevelDebug
	}
	var w io.Writer = os.Stdout
	closeLog := func() error { return nil }
	if strings.TrimSpace(cfg.File) != "" {
		rw, err := logging.NewRotatingWriter(cfg.File, cfg.MaxSizeMB, cfg.MaxBackups)
		if err != nil {
			return nil, nil, err
		}
		w = rw
		closeLog = rw.Close
	}
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: lvl})), closeLog, nil
}
