package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "deploy-agent.yaml")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadKeepsFileValuesAndFillsDefaults(t *testing.T) {
	path := writeFile(t, `
panel:
  url: http://panel.example:8081/
  enrollment_token: from-file
paths:
  apps_root: /opt/apps
  secrets_dir: /etc/secrets
runtime:
  tags: [edge, prod]
  heartbeat_interval_sec: 30
  lease_ttl_sec: 90
  lease_renew_sec: 30
logging:
  level: debug
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Panel.URL != "http://panel.example:8081" || cfg.Panel.EnrollmentToken != "from-file" {
		t.Fatalf("panel: %+v", cfg.Panel)
	}
	if cfg.Paths.DataDir != "/var/lib/geelato-agent" || cfg.Paths.AppsRoot != "/opt/apps" || cfg.Paths.SecretsDir != "/etc/secrets" {
		t.Fatalf("paths: %+v", cfg.Paths)
	}
	r := cfg.Runtime
	if strings.Join(r.Tags, ",") != "edge,prod" || r.HeartbeatIntervalSec != 30 || r.ClaimHoldSec != 25 ||
		r.LeaseTTLSec != 90 || r.LeaseRenewSec != 30 || r.JobTimeoutSec != 600 || r.JavaBin != "java" {
		t.Fatalf("runtime: %+v", r)
	}
	if cfg.Logging.Level != "debug" || cfg.DataPath("deploy.db") != filepath.Join(cfg.Paths.DataDir, "deploy.db") {
		t.Fatalf("logging: %+v", cfg.Logging)
	}
}

func TestEnvironmentOverridesFileValues(t *testing.T) {
	path := writeFile(t, `
panel:
  url: http://panel.example:8081
  enrollment_token: from-file
paths:
  apps_root: /opt/apps
`)
	t.Setenv("GEELATO_DEPLOY_PANEL_URL", "http://other.example:9000/")
	t.Setenv("GEELATO_DEPLOY_ENROLL_TOKEN", "from-env")
	t.Setenv("GEELATO_DEPLOY_DATA_DIR", "/srv/agent")
	t.Setenv("GEELATO_DEPLOY_APPS_ROOT", "/srv/apps")

	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Panel.URL != "http://other.example:9000" || cfg.Panel.EnrollmentToken != "from-env" ||
		cfg.Paths.DataDir != "/srv/agent" || cfg.Paths.AppsRoot != "/srv/apps" {
		t.Fatalf("overrides not applied: %+v", cfg)
	}

	// 没有设置的环境变量不会把文件里的值清掉
	os.Unsetenv("GEELATO_DEPLOY_ENROLL_TOKEN")
	cfg, err = Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Panel.EnrollmentToken != "from-file" {
		t.Fatalf("enrollment token: %q", cfg.Panel.EnrollmentToken)
	}
}

func TestLoadRejectsInvalidConfig(t *testing.T) {
	cases := map[string]string{
		"no panel url": `
paths:
  apps_root: /opt/apps
`,
		"renew not before expiry": `
panel:
  url: http://panel.example:8081
paths:
  apps_root: /opt/apps
runtime:
  lease_ttl_sec: 30
  lease_renew_sec: 30
`,
		"zero interval": `
panel:
  url: http://panel.example:8081
paths:
  apps_root: /opt/apps
runtime:
  heartbeat_interval_sec: 0
`,
		"not yaml": `panel: [unclosed`,
	}
	for name, body := range cases {
		if _, err := Load(writeFile(t, body)); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	if _, err := Load(filepath.Join(t.TempDir(), "missing.yaml")); err == nil {
		t.Error("missing file: want an error")
	}
}
