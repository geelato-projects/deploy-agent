package signer

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/geelato/deploy-agent/internal/deploy/api"
)

func signedJob(t *testing.T) (ed25519.PublicKey, *api.Job) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	job := &api.Job{
		ID: "job-0001", Type: api.TypeDeploy, App: "demo", Version: "1.0.0", AgentID: "agent_1",
		Artifact: api.Artifact{ID: "demo@1.0.0", SHA256: strings.Repeat("ab", 32), DownloadURL: "https://panel.example/api/agent/v1/artifacts/demo@1.0.0/download"},
		Recipe: api.Recipe{Executor: api.ExecutorHost, Host: api.HostConfig{Strategy: api.StrategyProcess},
			Healthcheck: api.Healthcheck{Type: api.HealthHTTP, Port: 8080}},
		Exp: time.Now().Add(time.Hour).Unix(),
	}
	if err := job.Validate(); err != nil {
		t.Fatal(err)
	}
	job.Signature = Sign(priv, job)
	return pub, job
}

func TestVerifyAcceptsSignedJob(t *testing.T) {
	pub, job := signedJob(t)
	if err := Verify(pub, job); err != nil {
		t.Fatalf("Verify: %v", err)
	}
}

func TestVerifyRejectsTamperedJobs(t *testing.T) {
	cases := map[string]func(*api.Job){
		"job id":       func(j *api.Job) { j.ID = "job-0002" },
		"attempt":      func(j *api.Job) { j.Attempt++ },
		"type":         func(j *api.Job) { j.Type = "rollback" },
		"app":          func(j *api.Job) { j.App = "other-app" },
		"version":      func(j *api.Job) { j.Version = "9.9.9" },
		"agent":        func(j *api.Job) { j.AgentID = "agent_2" },
		"artifact id":  func(j *api.Job) { j.Artifact.ID = "demo@9.9.9" },
		"artifact sha": func(j *api.Job) { j.Artifact.SHA256 = strings.Repeat("cd", 32) },
		"artifact url": func(j *api.Job) {
			j.Artifact.DownloadURL = "https://panel.example/api/agent/v1/artifacts/other@1/download"
		},
		"recipe jar":  func(j *api.Job) { j.Recipe.Host.Jar = "other.jar" },
		"recipe port": func(j *api.Job) { j.Recipe.Healthcheck.Port = 9999 },
		"recipe env":  func(j *api.Job) { j.Recipe.EnvFiles = []string{"/etc/geelato/secrets/extra.env"} },
		"recipe unit": func(j *api.Job) {
			j.Recipe.Host = api.HostConfig{Strategy: api.StrategySystemd, Unit: "geelato-app@demo"}
		},
		"expiry": func(j *api.Job) { j.Exp += 3600 },
	}
	for name, tamper := range cases {
		pub, job := signedJob(t)
		tamper(job)
		if err := Verify(pub, job); !errors.Is(err, ErrBadSignature) {
			t.Errorf("tampering %s: got %v, want ErrBadSignature", name, err)
		}
	}
}

func TestVerifyRejectsExpiredJob(t *testing.T) {
	pub, job := signedJob(t)
	job.Exp = time.Now().Add(-time.Second).Unix()
	if err := Verify(pub, job); !errors.Is(err, ErrExpired) {
		t.Fatalf("got %v, want ErrExpired", err)
	}
}

func TestVerifyRejectsOtherKeysAndBadSignatures(t *testing.T) {
	pub, job := signedJob(t)

	other, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := Verify(other, job); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("other key: got %v, want ErrBadSignature", err)
	}

	job.Signature = "not base64!"
	if err := Verify(pub, job); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("bad encoding: got %v, want ErrBadSignature", err)
	}

	if err := Verify(ed25519.PublicKey{1, 2, 3}, job); err == nil {
		t.Fatal("wrong key size: want an error")
	}
}
