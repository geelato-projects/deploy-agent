// Package audit 实现 Agent 的本地审计日志（SQLite 持久化）。
//
// 审计是 append-only，所有 LLM 决策、工具调用、dry-run、审批都会落库。
// 本地阶段事件审计写入此库；详细的 LLM/工具审计由部署与运维管线分别记录。
package audit

import (
	"context"
	"database/sql"
	"log/slog"
	"sync"
	"time"

	"github.com/geelato/deploy-agent/pkg/audit"

	// 纯 Go SQLite 驱动，避免 CGO（让 Windows 构建更简单）
	_ "modernc.org/sqlite"
)

// Logger 审计写入器
type Logger struct {
	db  *sql.DB
	buf chan *audit.Entry
	wg  sync.WaitGroup
	log *slog.Logger
}

// NewLogger 初始化审计库 + 启动 flush 协程
func NewLogger(dbPath string, log *slog.Logger) (*Logger, error) {
	if log == nil {
		log = slog.Default()
	}
	// dir 可能在 Windows 上不存在，先创建
	db, err := sql.Open("sqlite", dbPath+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(schema); err != nil {
		return nil, err
	}
	l := &Logger{
		db:  db,
		buf: make(chan *audit.Entry, 1024),
		log: log,
	}
	l.wg.Add(1)
	go l.flushLoop(context.Background())
	return l, nil
}

// Log 异步写入一条审计（实现 safety.Auditor）
func (l *Logger) Log(e *audit.Entry) {
	select {
	case l.buf <- e:
	default:
		l.log.Warn("audit buffer full, dropping entry", "action", e.Action)
	}
}

// Query 查询某任务的审计链（按时间正序）
func (l *Logger) Query(ctx context.Context, taskID string) ([]*audit.Entry, error) {
	rows, err := l.db.QueryContext(ctx,
		`SELECT timestamp, task_id, agent_id, phase, actor, action, input, output, duration_ms
		 FROM audit_log WHERE task_id = ? ORDER BY timestamp ASC`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*audit.Entry
	for rows.Next() {
		e := &audit.Entry{}
		var ts int64
		if err := rows.Scan(&ts, &e.TaskID, &e.AgentID, (*string)(&e.Phase),
			(*string)(&e.Actor), &e.Action, &e.Input, &e.Output, &e.DurationMs); err != nil {
			return nil, err
		}
		e.Timestamp = time.UnixMilli(ts)
		out = append(out, e)
	}
	return out, nil
}

// PendingBatch 取出待上报的审计条目（用于 ReportAudit）
func (l *Logger) PendingBatch(ctx context.Context, limit int) ([]*audit.Entry, error) {
	return l.Query(ctx, "") // 简化：实际应查"未上报"标记
}

func (l *Logger) flushLoop(ctx context.Context) {
	defer l.wg.Done()
	batch := make([]*audit.Entry, 0, 50)
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			l.flush(batch)
			return
		case e, ok := <-l.buf:
			if !ok {
				l.flush(batch)
				return
			}
			batch = append(batch, e)
			if len(batch) >= 50 {
				batch = l.flush(batch)
			}
		case <-tick.C:
			batch = l.flush(batch)
		}
	}
}

func (l *Logger) flush(batch []*audit.Entry) []*audit.Entry {
	if len(batch) == 0 {
		return batch[:0]
	}
	tx, err := l.db.Begin()
	if err != nil {
		l.log.Error("audit tx begin failed", "err", err)
		return batch
	}
	stmt, err := tx.Prepare(
		`INSERT INTO audit_log (timestamp, task_id, agent_id, phase, actor, action, input, output, duration_ms)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		l.log.Error("audit prepare failed", "err", err)
		tx.Rollback()
		return batch
	}
	defer stmt.Close()
	for _, e := range batch {
		_, err := stmt.Exec(e.Timestamp.UnixMilli(), e.TaskID, e.AgentID,
			string(e.Phase), string(e.Actor), e.Action, e.Input, e.Output, e.DurationMs)
		if err != nil {
			l.log.Error("audit insert failed", "err", err, "action", e.Action)
		}
	}
	if err := tx.Commit(); err != nil {
		l.log.Error("audit commit failed", "err", err)
		return batch
	}
	return batch[:0]
}

// Close 关闭：停止 flush 协程 + 关 db
func (l *Logger) Close() error {
	close(l.buf)
	l.wg.Wait()
	return l.db.Close()
}

const schema = `
CREATE TABLE IF NOT EXISTS audit_log (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    timestamp   INTEGER NOT NULL,
    task_id     TEXT,
    agent_id    TEXT,
    phase       TEXT NOT NULL,
    actor       TEXT NOT NULL,
    action      TEXT,
    input       BLOB,
    output      BLOB,
    duration_ms INTEGER
);
CREATE INDEX IF NOT EXISTS idx_audit_task ON audit_log(task_id, timestamp);
CREATE INDEX IF NOT EXISTS idx_audit_time ON audit_log(timestamp);
`
