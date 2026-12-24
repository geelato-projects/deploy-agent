package signer

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"testing"

	"github.com/geelato/deploy-agent/internal/deploy/api"
)

func signedUninstallJob(t *testing.T) (ed25519.PublicKey, *api.Job) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	job := &api.Job{
		ID: "job-0001", Type: api.TypeUninstall, App: "demo", AgentID: "agent_1",
		Recipe: api.Recipe{Executor: api.ExecutorHost, Host: api.HostConfig{Strategy: api.StrategyProcess}},
		Exp:    253370736000,
	}
	if err := job.Validate(); err != nil {
		t.Fatal(err)
	}
	job.Signature = Sign(priv, job)
	return pub, job
}

func TestVerifyAcceptsUninstallJob(t *testing.T) {
	pub, job := signedUninstallJob(t)
	if err := Verify(pub, job); err != nil {
		t.Fatalf("Verify: %v", err)
	}
}

func TestVerifyRejectsTamperedUninstallJob(t *testing.T) {
	cases := map[string]func(*api.Job){
		"app":      func(j *api.Job) { j.App = "other" },
		"recipe":   func(j *api.Job) { j.Recipe.Host.Strategy = api.StrategySystemd },
		"artifact": func(j *api.Job) { j.Artifact.SHA256 = strings64() },
	}
	for name, tamper := range cases {
		pub, job := signedUninstallJob(t)
		tamper(job)
		if err := Verify(pub, job); !errors.Is(err, ErrBadSignature) {
			t.Errorf("tampering %s: got %v, want ErrBadSignature", name, err)
		}
	}
}

func strings64() string {
	const hexdigits = "0123456789abcdef"
	out := make([]byte, 64)
	for i := range out {
		out[i] = hexdigits[i%16]
	}
	return string(out)
}
