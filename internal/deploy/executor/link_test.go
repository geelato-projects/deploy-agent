package executor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadLink(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "current")

	if target, err := readLink(link); err != nil || target != "" {
		t.Fatalf("missing link: target=%q err=%v", target, err)
	}
	if err := os.Mkdir(link, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := readLink(link); err == nil || !strings.Contains(err.Error(), "not a link") {
		t.Fatalf("plain directory: %v", err)
	}
}

func TestReplaceLinkSwitchesTargetWithoutTouchingReleases(t *testing.T) {
	dir := t.TempDir()
	names := []string{"1.0.0", "1.0.1", "1.0.2"}
	abs := make([]string, len(names))
	for i, name := range names {
		abs[i] = filepath.Join(dir, "releases", name)
		if err := os.MkdirAll(abs[i], 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(abs[i], "marker"), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(dir, "current")

	for i, name := range names {
		if err := replaceLink(link, filepath.Join("releases", name), abs[i]); err != nil {
			t.Fatalf("switch to %s: %v", name, err)
		}
		target, err := readLink(link)
		if err != nil || !samePath(target, abs[i]) {
			t.Fatalf("current → %q, want %q (%v)", target, abs[i], err)
		}
		data, err := os.ReadFile(filepath.Join(link, "marker"))
		if err != nil || string(data) != name {
			t.Fatalf("through current, marker = %q, %v", data, err)
		}
	}
	if fileExists(link + ".tmp") {
		t.Fatal("temporary link left behind")
	}
	for _, name := range names {
		if !fileExists(filepath.Join(dir, "releases", name, "marker")) {
			t.Fatalf("release %s was modified", name)
		}
	}
}

func TestReplaceLinkRefusesToReplacePlainDirectory(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	plain := filepath.Join(dir, "plain")
	if err := os.MkdirAll(plain, 0o755); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(plain, "keep.txt")
	if err := os.WriteFile(keep, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}

	err := replaceLink(plain, "target", target)
	if err == nil {
		t.Fatal("want an error when the link position holds a real directory")
	}
	if data, err := os.ReadFile(keep); err != nil || string(data) != "data" {
		t.Fatalf("real directory was damaged: %q %v", data, err)
	}
	if fileExists(plain + ".tmp") {
		t.Fatal("temporary link left behind")
	}
}

func TestCurrentVersionFollowsTheLink(t *testing.T) {
	e, appDir := newAppDir(t)
	if v, err := e.CurrentVersion(testApp); err != nil || v != "" {
		t.Fatalf("before any deploy: %q %v", v, err)
	}
	makeReleases(t, filepath.Join(appDir, "releases"), []string{"1.0.0", "1.0.1"})
	if err := replaceLink(filepath.Join(appDir, "current"), filepath.Join("releases", "1.0.0"), filepath.Join(appDir, "releases", "1.0.0")); err != nil {
		t.Fatal(err)
	}
	if v, err := e.CurrentVersion(testApp); err != nil || v != "1.0.0" {
		t.Fatalf("current = %q %v", v, err)
	}
	// 别的应用目录里 current 是个普通目录：必须报错，不能当成"还没部署"
	other := filepath.Join(e.opt.AppsRoot, "other")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(other, "current"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := e.CurrentVersion("other"); err == nil {
		t.Fatal("a plain directory in place of current must be reported")
	}
}
