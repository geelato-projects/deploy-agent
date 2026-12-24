// Package jobstore 为每次任务执行在 <paths.data_dir>/jobs/<随机目录>/ 下保存任务协议、日志和结果文件。
package jobstore

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/geelato/deploy-agent/internal/deploy/api"
)

const (
	JobFile    = "job.json"
	AgentLog   = "agent.log"
	TaskLog    = "task.log"
	ResultFile = "result.json"
)

// Dir 表示一次任务执行的归档目录。
type Dir struct {
	path     string
	agentLog *os.File
	taskLog  *os.File
	agentMu  sync.Mutex
	taskMu   sync.Mutex
	closed   bool
	closeMu  sync.Mutex
}

// Create 在 baseDir 下创建随机的任务目录（0700），并创建 agent.log / task.log。
func Create(baseDir, jobID string) (*Dir, error) {
	if baseDir == "" {
		return nil, errors.New("jobs base directory is empty")
	}
	if err := os.MkdirAll(baseDir, 0o700); err != nil {
		return nil, fmt.Errorf("create jobs dir: %w", err)
	}
	var dirPath string
	for attempt := 0; attempt < 10; attempt++ {
		suffix, err := randomHex(4)
		if err != nil {
			return nil, err
		}
		name := fmt.Sprintf("%s-%s", time.Now().Format("20060102-150405"), suffix)
		dirPath = filepath.Join(baseDir, name)
		if err := os.Mkdir(dirPath, 0o700); err == nil {
			break
		} else if !os.IsExist(err) {
			return nil, fmt.Errorf("create job dir %s: %w", dirPath, err)
		}
		dirPath = ""
	}
	if dirPath == "" {
		return nil, fmt.Errorf("could not allocate a unique job directory for %s", jobID)
	}
	agentLog, err := os.OpenFile(filepath.Join(dirPath, AgentLog), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		os.RemoveAll(dirPath)
		return nil, fmt.Errorf("create %s: %w", AgentLog, err)
	}
	taskLog, err := os.OpenFile(filepath.Join(dirPath, TaskLog), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		agentLog.Close()
		os.RemoveAll(dirPath)
		return nil, fmt.Errorf("create %s: %w", TaskLog, err)
	}
	return &Dir{path: dirPath, agentLog: agentLog, taskLog: taskLog}, nil
}

// OpenExisting 打开已有任务目录（调试模式直接使用用户指定目录，不创建随机子目录）。
// agent.log / task.log 每次打开时覆盖写入；job.json 由调用方读取，不会被修改。
func OpenExisting(dir string) (*Dir, error) {
	if dir == "" {
		return nil, errors.New("job directory is empty")
	}
	info, err := os.Stat(dir)
	if err != nil {
		return nil, fmt.Errorf("stat job dir %s: %w", dir, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("job path %s is not a directory", dir)
	}
	agentLog, err := os.OpenFile(filepath.Join(dir, AgentLog), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", AgentLog, err)
	}
	taskLog, err := os.OpenFile(filepath.Join(dir, TaskLog), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		agentLog.Close()
		return nil, fmt.Errorf("open %s: %w", TaskLog, err)
	}
	return &Dir{path: dir, agentLog: agentLog, taskLog: taskLog}, nil
}

func randomHex(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate random job dir: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// Path 返回任务目录路径；nil 返回空串。
func (d *Dir) Path() string {
	if d == nil {
		return ""
	}
	return d.path
}

// WriteJob 保存任务协议原文到 job.json（原子写入）。
func (d *Dir) WriteJob(raw []byte) error {
	if d == nil {
		return nil
	}
	return writeAtomic(filepath.Join(d.path, JobFile), raw)
}

// Agentf 追加一行 Agent 自身任务日志到 agent.log，自动加时间戳和换行。
func (d *Dir) Agentf(format string, args ...any) error {
	if d == nil {
		return nil
	}
	d.agentMu.Lock()
	defer d.agentMu.Unlock()
	if d.closed || d.agentLog == nil {
		return os.ErrClosed
	}
	return appendLines(d.agentLog, fmt.Sprintf(format, args...))
}

// Task 追加任务执行日志到 task.log，自动加时间戳和换行。
func (d *Dir) Task(line string) error {
	if d == nil {
		return nil
	}
	d.taskMu.Lock()
	defer d.taskMu.Unlock()
	if d.closed || d.taskLog == nil {
		return os.ErrClosed
	}
	return appendLines(d.taskLog, line)
}

// WriteResult 将最终执行结果原子写入 result.json。
func (d *Dir) WriteResult(result *api.CompleteRequest) error {
	if d == nil || result == nil {
		return nil
	}
	data, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal result: %w", err)
	}
	data = append(data, '\n')
	return writeAtomic(filepath.Join(d.path, ResultFile), data)
}

func appendLines(f *os.File, text string) error {
	stamp := time.Now().Format(time.RFC3339)
	lines := splitLines(text)
	var buf []byte
	for _, line := range lines {
		buf = append(buf, stamp...)
		buf = append(buf, ' ')
		buf = append(buf, line...)
		buf = append(buf, '\n')
	}
	_, err := f.Write(buf)
	return err
}

func splitLines(text string) []string {
	if text == "" {
		return []string{""}
	}
	var out []string
	start := 0
	for i := 0; i < len(text); i++ {
		if text[i] == '\n' {
			line := text[start:i]
			if len(line) > 0 && line[len(line)-1] == '\r' {
				line = line[:len(line)-1]
			}
			out = append(out, line)
			start = i + 1
		}
	}
	if start < len(text) {
		line := text[start:]
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		out = append(out, line)
	}
	if len(out) == 0 {
		return []string{text}
	}
	return out
}

func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		// Windows 下目标已存在时 Rename 可能失败，先移除再重命名
		if removeErr := os.Remove(path); removeErr == nil {
			if err2 := os.Rename(tmpName, path); err2 == nil {
				cleanup = false
				return nil
			}
		}
		return err
	}
	cleanup = false
	return nil
}

// Close 关闭日志文件，可重复调用。
func (d *Dir) Close() error {
	if d == nil {
		return nil
	}
	d.closeMu.Lock()
	defer d.closeMu.Unlock()
	if d.closed {
		return nil
	}
	d.closed = true
	d.agentMu.Lock()
	defer d.agentMu.Unlock()
	d.taskMu.Lock()
	defer d.taskMu.Unlock()
	var firstErr error
	if d.agentLog != nil {
		if err := d.agentLog.Close(); err != nil {
			firstErr = err
		}
		d.agentLog = nil
	}
	if d.taskLog != nil {
		if err := d.taskLog.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		d.taskLog = nil
	}
	return firstErr
}
