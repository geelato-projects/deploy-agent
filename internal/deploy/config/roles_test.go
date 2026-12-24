package config

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestRolesDefaultAndMultiple(t *testing.T) {
	cfg, err := Load(writeFile(t, `
panel:
  url: http://panel.example:8081
`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(cfg.Agent.Roles, ",") != "deploy" || !cfg.HasRole(RoleDeploy) || cfg.HasRole(RoleOps) {
		t.Fatalf("default roles: %v", cfg.Agent.Roles)
	}

	dir := t.TempDir()
	cfg, err = Load(writeFile(t, `
panel:
  url: http://panel.example:8081
agent:
  roles: [ops, deploy, ops]
ops:
  safety:
    whitelist_paths: ['`+dir+`']
`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(cfg.Agent.Roles, ",") != "ops,deploy" || !cfg.HasRole(RoleOps) || !cfg.HasRole(RoleDeploy) {
		t.Fatalf("roles: %v", cfg.Agent.Roles)
	}
	if cfg.Ops.Safety.DryRunEnabled != true || cfg.Ops.MaxConcurrent != 1 || cfg.Ops.ApprovalTimeoutSec != 600 {
		t.Fatalf("ops defaults: %+v", cfg.Ops)
	}
}

func TestRolesFromEnv(t *testing.T) {
	t.Setenv("GEELATO_AGENT_ROLES", "ops, deploy")
	dir := t.TempDir()
	cfg, err := Load(writeFile(t, `
panel:
  url: http://panel.example:8081
ops:
  safety:
    whitelist_paths: ['`+dir+`']
`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(cfg.Agent.Roles, ",") != "ops,deploy" {
		t.Fatalf("roles from env: %v", cfg.Agent.Roles)
	}
}

func TestOpsRoleRequiresAbsoluteWhitelist(t *testing.T) {
	cases := map[string]string{
		"missing whitelist": `
panel:
  url: http://panel.example:8081
agent:
  roles: [ops]
`,
		"relative whitelist": `
panel:
  url: http://panel.example:8081
agent:
  roles: [ops]
ops:
  safety:
    whitelist_paths: [relative/dir]
`,
		"unknown role": `
panel:
  url: http://panel.example:8081
agent:
  roles: [ops, shell]
`,
	}
	for name, body := range cases {
		if _, err := Load(writeFile(t, body)); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
	dir := t.TempDir()
	if _, err := Load(writeFile(t, `
panel:
  url: http://panel.example:8081
agent:
  roles: [ops]
ops:
  safety:
    whitelist_paths: ['`+filepath.Clean(dir)+`']
`)); err != nil {
		t.Fatalf("valid ops config rejected: %v", err)
	}
}
