package panelclient

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/geelato/deploy-agent/internal/deploy/api"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func server(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	c, err := New(srv.URL, "token", quiet)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestUnauthorizedIsReportedAsErrUnauthorized(t *testing.T) {
	c := server(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
	ctx := context.Background()
	if _, err := c.Register(ctx, &api.RegisterRequest{}); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("register: %v", err)
	}
	if _, err := c.Heartbeat(ctx, &api.HeartbeatRequest{}); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("heartbeat: %v", err)
	}
	if _, err := c.Claim(ctx, time.Second); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("claim: %v", err)
	}
	if err := c.Complete(ctx, "job-0001", &api.CompleteRequest{Status: api.StatusSucceeded}); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("complete: %v", err)
	}
}

func TestErrorCarriesStatusAndBody(t *testing.T) {
	c := server(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/agent/v1/jobs/job-0001/complete" || r.Header.Get("Authorization") != "Bearer token" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusConflict)
		w.Write([]byte(`{"error":"job is already succeeded"}`))
	})
	err := c.Complete(context.Background(), "job-0001", &api.CompleteRequest{Status: api.StatusSucceeded})
	var perr *Error
	if !errors.As(err, &perr) {
		t.Fatalf("Complete: %v", err)
	}
	if perr.Status != http.StatusConflict || perr.Method != http.MethodPost || perr.Path != "/api/agent/v1/jobs/job-0001/complete" ||
		!strings.Contains(perr.Error(), "job is already succeeded") {
		t.Fatalf("error: %+v", perr)
	}
	if errors.Is(err, ErrUnauthorized) {
		t.Fatal("a 409 must not look like a rejected token")
	}
}

func TestClaimReturnsNilWhenThereIsNoJob(t *testing.T) {
	c := server(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/agent/v1/jobs/claim" || r.URL.Query().Get("wait") != "7" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	job, err := c.Claim(context.Background(), 7*time.Second)
	if err != nil || job != nil {
		t.Fatalf("claim: %+v %v", job, err)
	}
}

func TestClaimRejectsAJobOutsideTheContract(t *testing.T) {
	// 面板被攻破或版本不匹配时可能下发契约之外的内容：宁可领不到，也不执行
	c := server(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"job-0001","attempt":1,"type":"deploy","app":"demo","version":"1.0.0","agent_id":"agent_1",` +
			`"artifact":{"id":"demo@1.0.0","sha256":"` + strings.Repeat("ab", 32) + `","download_url":"https://panel.example/d"},` +
			`"recipe":{"executor":"host","host":{"strategy":"process"},"healthcheck":{"type":"http","port":8080}},"exp":1,"signature":"s","note":"extra"}`))
	})
	job, err := c.Claim(context.Background(), time.Second)
	if err == nil || job != nil {
		t.Fatalf("claim: %+v %v", job, err)
	}
}

func TestDownloadRejectsRelativeURL(t *testing.T) {
	c := server(t, func(w http.ResponseWriter, _ *http.Request) {
		t.Error("server must not be called for a relative download_url")
	})
	job := &api.Job{ID: "job-0001", Artifact: api.Artifact{ID: "demo@1.0.0", DownloadURL: "/api/agent/v1/artifacts/demo@1.0.0/download"}}
	if body, err := c.Download(context.Background(), job); err == nil {
		body.Close()
		t.Fatal("relative download_url must be rejected")
	}
	if body, err := c.Download(context.Background(), &api.Job{ID: "job-0002"}); err == nil || !strings.Contains(err.Error(), "empty") {
		if body != nil {
			body.Close()
		}
		t.Fatalf("empty download_url error = %v", err)
	}
}

func TestNewRejectsInvalidURLs(t *testing.T) {
	for _, bad := range []string{"", "panel", "http://", "://x", "ftp://"} {
		if _, err := New(bad, "", quiet); err == nil {
			t.Errorf("%q: want an error", bad)
		}
	}
	if _, err := New("http://panel.example:8081/", "", quiet); err != nil {
		t.Fatalf("valid url: %v", err)
	}
}
