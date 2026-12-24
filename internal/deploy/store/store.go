// Package store 保存部署任务的本地状态：幂等记录与日志，落在 SQLite（WAL）里。
package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	_ "modernc.org/sqlite"

	"github.com/geelato/deploy-agent/internal/deploy/api"
)

// 本地任务状态
const (
	StatusRunning     = "running"
	StatusInterrupted = "interrupted"
)

// logCap 每个任务在本地保留的日志行数
const logCap = 2000

// Store 本地任务库
type Store struct {
	db  *sql.DB
	log *slog.Logger
	mu  sync.Mutex
}

// LogLine 一行任务日志
type LogLine struct {
	Ts   int64
	Line string
}

// JobRow 一条任务记录
type JobRow struct {
	JobID      string
	Type       string
	App        string
	Version    string
	Status     string
	Result     *api.CompleteRequest
	StartedAt  int64
	FinishedAt int64
}

const schema = `
CREATE TABLE IF NOT EXISTS jobs_local (
    job_id      TEXT PRIMARY KEY,
    job_type    TEXT NOT NULL DEFAULT 'deploy',
    app         TEXT,
    version     TEXT,
    status      TEXT NOT NULL,
    result_json TEXT,
    started_at  INTEGER,
    finished_at INTEGER,
    updated_at  INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS job_logs (
    id     INTEGER PRIMARY KEY AUTOINCREMENT,
    job_id TEXT NOT NULL,
    ts     INTEGER NOT NULL,
    line   TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_job_logs ON job_logs(job_id, id);
`

// Open 打开（必要时创建）任务库
func Open(path string, log *slog.Logger) (*Store, error) {
	if log == nil {
		log = slog.Default()
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("init store %s: %w", path, err)
	}
	// 旧库迁移：补上 job_type 列
	if err := ensureColumn(db, "jobs_local", "job_type", "TEXT NOT NULL DEFAULT 'deploy'"); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate store %s: %w", path, err)
	}
	return &Store{db: db, log: log}, nil
}

func ensureColumn(db *sql.DB, table, column, ddl string) error {
	rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return err
	}
	found := false
	for rows.Next() {
		var cid int
		var name, typ string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			rows.Close()
			return err
		}
		if name == column {
			found = true
			break
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if found {
		return nil
	}
	_, err = db.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + column + ` ` + ddl)
	return err
}

// Close 关闭任务库
func (s *Store) Close() error {
	return s.db.Close()
}

// RecoverInterrupted 把上次进程中断时留在 running 的记录标记为 interrupted，返回条数
func (s *Store) RecoverInterrupted() (int, error) {
	res, err := s.db.Exec(`UPDATE jobs_local SET status = ?, updated_at = ? WHERE status = ?`,
		StatusInterrupted, nowMs(), StatusRunning)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// Begin 登记一次部署任务执行（兼容旧调用）
func (s *Store) Begin(jobID, app, version string) (replay *api.CompleteRequest, isReplay bool, err error) {
	return s.BeginJob(jobID, api.TypeDeploy, app, version)
}

// BeginJob 登记一次任务执行。任务已有终态时返回当时的终态结果与 replay=true，调用方应原样重放而不重跑。
func (s *Store) BeginJob(jobID, jobType, app, version string) (replay *api.CompleteRequest, isReplay bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if jobType == "" {
		jobType = api.TypeDeploy
	}

	var status, result string
	err = s.db.QueryRow(`SELECT status, COALESCE(result_json, '') FROM jobs_local WHERE job_id = ?`, jobID).Scan(&status, &result)
	if errors.Is(err, sql.ErrNoRows) {
		_, err = s.db.Exec(`INSERT INTO jobs_local (job_id, job_type, app, version, status, started_at, updated_at)
		                    VALUES (?, ?, ?, ?, ?, ?, ?)`, jobID, jobType, app, version, StatusRunning, nowMs(), nowMs())
		return nil, false, err
	}
	if err != nil {
		return nil, false, err
	}
	if status == api.StatusSucceeded || status == api.StatusFailed {
		var r api.CompleteRequest
		if err := json.Unmarshal([]byte(result), &r); err != nil {
			return nil, false, fmt.Errorf("decode stored result of %s: %w", jobID, err)
		}
		return &r, true, nil
	}
	_, err = s.db.Exec(`UPDATE jobs_local SET job_type = ?, app = ?, version = ?, status = ?, result_json = NULL,
	                     started_at = ?, finished_at = NULL, updated_at = ? WHERE job_id = ?`,
		jobType, app, version, StatusRunning, nowMs(), nowMs(), jobID)
	return nil, false, err
}

// Finish 记录任务终态
func (s *Store) Finish(jobID string, result *api.CompleteRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, err := json.Marshal(result)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`UPDATE jobs_local SET status = ?, result_json = ?, finished_at = ?, updated_at = ?
	                    WHERE job_id = ?`, result.Status, string(data), result.FinishedAt, nowMs(), jobID)
	return err
}

// AppendLogs 追加日志，并把这批日志所属任务的日志裁到保留上限
func (s *Store) AppendLogs(jobID string, lines []string) error {
	if len(lines) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	stmt, err := tx.Prepare(`INSERT INTO job_logs (job_id, ts, line) VALUES (?, ?, ?)`)
	if err != nil {
		tx.Rollback()
		return err
	}
	ts := nowMs()
	for _, line := range lines {
		if _, err := stmt.Exec(jobID, ts, line); err != nil {
			stmt.Close()
			tx.Rollback()
			return err
		}
	}
	stmt.Close()
	// 只留最近 logCap 行：第 logCap+1 新的行及其之前的都删掉；行数不足时子查询为空，不会删除任何东西
	if _, err := tx.Exec(`DELETE FROM job_logs WHERE job_id = ? AND id <=
	                      (SELECT id FROM job_logs WHERE job_id = ? ORDER BY id DESC LIMIT 1 OFFSET ?)`,
		jobID, jobID, logCap); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// Logs 返回任务最近的日志（最多 tail 行），按时间正序
func (s *Store) Logs(jobID string, tail int) ([]LogLine, error) {
	if tail <= 0 || tail > logCap {
		tail = logCap
	}
	rows, err := s.db.Query(`SELECT ts, line FROM
	                         (SELECT id, ts, line FROM job_logs WHERE job_id = ? ORDER BY id DESC LIMIT ?)
	                         ORDER BY id`, jobID, tail)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LogLine
	for rows.Next() {
		var l LogLine
		if err := rows.Scan(&l.Ts, &l.Line); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// List 列出全部任务，新的在前
func (s *Store) List() ([]JobRow, error) {
	rows, err := s.db.Query(`SELECT job_id, COALESCE(job_type, 'deploy'), COALESCE(app, ''), COALESCE(version, ''), status, COALESCE(result_json, ''),
	                         COALESCE(started_at, 0), COALESCE(finished_at, 0) FROM jobs_local ORDER BY updated_at DESC, rowid DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []JobRow
	for rows.Next() {
		r, err := scanJob(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// Get 读取一条任务记录，不存在时返回 sql.ErrNoRows
func (s *Store) Get(jobID string) (*JobRow, error) {
	row := s.db.QueryRow(`SELECT job_id, COALESCE(job_type, 'deploy'), COALESCE(app, ''), COALESCE(version, ''), status, COALESCE(result_json, ''),
	                      COALESCE(started_at, 0), COALESCE(finished_at, 0) FROM jobs_local WHERE job_id = ?`, jobID)
	r, err := scanJob(row.Scan)
	if err != nil {
		return nil, err
	}
	return r, nil
}

func scanJob(scan func(dest ...any) error) (*JobRow, error) {
	var r JobRow
	var result string
	if err := scan(&r.JobID, &r.Type, &r.App, &r.Version, &r.Status, &result, &r.StartedAt, &r.FinishedAt); err != nil {
		return nil, err
	}
	if r.Type == "" {
		r.Type = api.TypeDeploy
	}
	if result != "" {
		var res api.CompleteRequest
		if err := json.Unmarshal([]byte(result), &res); err != nil {
			return nil, fmt.Errorf("decode stored result of %s: %w", r.JobID, err)
		}
		r.Result = &res
	}
	return &r, nil
}

func nowMs() int64 { return time.Now().UnixMilli() }
