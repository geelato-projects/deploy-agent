package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"

	"github.com/geelato/deploy-agent/internal/deploy/api"
)

func openStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "nested", "deploy.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestFinishedJobIsReplayed(t *testing.T) {
	s := openStore(t)
	replay, isReplay, err := s.Begin("job-0001", "demo", "1.0.0")
	if err != nil || isReplay || replay != nil {
		t.Fatalf("first Begin: replay=%v isReplay=%v err=%v", replay, isReplay, err)
	}

	done := &api.CompleteRequest{Status: api.StatusFailed, Error: "healthcheck: not healthy after 3 attempts: http 503",
		Rollback: &api.RollbackInfo{Performed: true, Version: "0.9.0", Healthy: true}, StartedAt: 1, FinishedAt: 2}
	if err := s.Finish("job-0001", done); err != nil {
		t.Fatal(err)
	}

	replay, isReplay, err = s.Begin("job-0001", "demo", "1.0.0")
	if err != nil || !isReplay {
		t.Fatalf("second Begin: replay=%v isReplay=%v err=%v", replay, isReplay, err)
	}
	if !reflect.DeepEqual(replay, done) {
		t.Fatalf("replayed %+v, stored %+v", replay, done)
	}
	row, err := s.Get("job-0001")
	if err != nil {
		t.Fatal(err)
	}
	if row.Status != api.StatusFailed || row.Result == nil || row.Result.Rollback == nil || !row.Result.Rollback.Performed {
		t.Fatalf("Get: %+v", row)
	}
}

func TestInterruptedJobRunsAgain(t *testing.T) {
	s := openStore(t)
	if _, isReplay, err := s.Begin("job-0001", "demo", "1.0.0"); err != nil || isReplay {
		t.Fatalf("Begin: isReplay=%v err=%v", isReplay, err)
	}

	// 模拟进程被杀：记录停在 running，下次启动时被标记为 interrupted
	if n, err := s.RecoverInterrupted(); err != nil || n != 1 {
		t.Fatalf("RecoverInterrupted: n=%d err=%v", n, err)
	}
	if n, err := s.RecoverInterrupted(); err != nil || n != 0 {
		t.Fatalf("second RecoverInterrupted: n=%d err=%v", n, err)
	}
	row, err := s.Get("job-0001")
	if err != nil || row.Status != StatusInterrupted || row.Result != nil {
		t.Fatalf("Get: %+v err=%v", row, err)
	}

	replay, isReplay, err := s.Begin("job-0001", "demo", "1.0.0")
	if err != nil || isReplay || replay != nil {
		t.Fatalf("Begin after interrupt: replay=%v isReplay=%v err=%v", replay, isReplay, err)
	}
	row, err = s.Get("job-0001")
	if err != nil || row.Status != StatusRunning {
		t.Fatalf("Get: %+v err=%v", row, err)
	}
}

func TestLogRing(t *testing.T) {
	s := openStore(t)
	s.Begin("job-0001", "demo", "1.0.0")
	s.Begin("job-0002", "demo", "1.0.1")

	total := logCap + 37
	line := func(i int) string { return "line " + strconv.Itoa(i) }
	for first := 0; first < total; first += 100 {
		last := min(first+100, total)
		batch := make([]string, 0, last-first)
		for i := first; i < last; i++ {
			batch = append(batch, line(i))
		}
		if err := s.AppendLogs("job-0001", batch); err != nil {
			t.Fatal(err)
		}
	}

	lines, err := s.Logs("job-0001", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != logCap || lines[0].Line != line(37) || lines[len(lines)-1].Line != line(total-1) {
		t.Fatalf("kept %d lines, first %q, last %q", len(lines), lines[0].Line, lines[len(lines)-1].Line)
	}
	tail, err := s.Logs("job-0001", 5)
	if err != nil || len(tail) != 5 || tail[0].Line != line(total-5) || tail[4].Line != line(total-1) {
		t.Fatalf("tail: %v err=%v", tail, err)
	}
	if other, err := s.Logs("job-0002", 0); err != nil || len(other) != 0 {
		t.Fatalf("logs of another job: %v err=%v", other, err)
	}
	if err := s.AppendLogs("job-0001", nil); err != nil {
		t.Fatal(err)
	}
}

func TestListIsNewestFirst(t *testing.T) {
	s := openStore(t)
	s.Begin("job-0001", "demo", "1.0.0")
	s.Finish("job-0001", &api.CompleteRequest{Status: api.StatusSucceeded, FinishedAt: 1})
	s.Begin("job-0002", "demo", "1.0.1")
	rows, err := s.List()
	if err != nil || len(rows) != 2 || rows[0].JobID != "job-0002" || rows[1].Result == nil || rows[1].App != "demo" {
		t.Fatalf("List: %+v err=%v", rows, err)
	}
}

func TestGetMissingJob(t *testing.T) {
	s := openStore(t)
	if _, err := s.Get("job-9999"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("want sql.ErrNoRows, got %v", err)
	}
}
