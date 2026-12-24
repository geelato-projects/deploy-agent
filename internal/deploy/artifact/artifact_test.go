package artifact

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
)

func pack(t *testing.T, files []File) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := Pack(&buf, files); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// gunzip 解开 Pack 的输出；Unpack 与 ReadFile 接收的是未压缩的 tar 流
func gunzip(t *testing.T, data []byte) io.Reader {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	return gz
}

func TestPackUnpackRoundTrip(t *testing.T) {
	jar := []byte("PK\x03\x04 fake jar")
	data := pack(t, append(JarFiles(jar, map[string]string{"APP_PORT": "18091", "APP_VERSION": "1.0.0"}),
		File{Name: "lib/extra.txt", Data: []byte("nested")},
		File{Name: "bin/start.sh", Data: []byte("#!/bin/sh\n"), Executable: true}))

	dir := t.TempDir()
	if err := Unpack(gunzip(t, data), dir); err != nil {
		t.Fatalf("Unpack: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "app.jar"))
	if err != nil || !bytes.Equal(got, jar) {
		t.Fatalf("app.jar: %v %q", err, got)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "lib", "extra.txt")); err != nil || string(got) != "nested" {
		t.Fatalf("nested file: %v %q", err, got)
	}
	if got, err := os.ReadFile(filepath.Join(dir, EnvFile)); err != nil || string(got) != "APP_PORT=18091\nAPP_VERSION=1.0.0\n" {
		t.Fatalf("run.env: %v %q", err, got)
	}
	// Windows 不保留可执行位，只在不依赖它的系统上检查
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(dir, "bin", "start.sh"))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode()&0o100 == 0 {
			t.Errorf("executable bit lost: %v", info.Mode())
		}
	}
}

// rawTar 按给定的头逐条写入，用来构造 Pack 不会产出的危险条目
func rawTar(t *testing.T, headers []*tar.Header) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, h := range headers {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := tw.Write(bytes.Repeat([]byte("x"), int(h.Size))); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestUnpackRejectsDangerousEntries(t *testing.T) {
	regular := func(name string) *tar.Header {
		return &tar.Header{Typeflag: tar.TypeReg, Name: name, Size: 5, Mode: 0o644}
	}
	cases := map[string][]*tar.Header{
		"parent traversal":   {regular("../escape.txt")},
		"deep traversal":     {regular("a/../../escape.txt")},
		"absolute":           {regular("/tmp/escape.txt")},
		"drive letter":       {regular(`C:/escape.txt`)},
		"backslash parent":   {regular(`..\escape.txt`)},
		"empty name":         {regular("")},
		"symlink":            {{Typeflag: tar.TypeSymlink, Name: "link", Linkname: "/etc/passwd", Mode: 0o777}},
		"hardlink":           {{Typeflag: tar.TypeLink, Name: "hard", Linkname: "app.jar"}},
		"char device":        {{Typeflag: tar.TypeChar, Name: "dev/zero"}},
		"good then bad":      {regular("app.jar"), regular("../escape.txt")},
		"dir then traversal": {{Typeflag: tar.TypeDir, Name: "lib/", Mode: 0o755}, regular("lib/../../../escape.txt")},
	}
	for name, headers := range cases {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "release")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			err := Unpack(gunzip(t, rawTar(t, headers)), dir)
			if err == nil {
				t.Fatalf("want an error for %v", headers)
			}
			if outside := filepath.Join(filepath.Dir(dir), "escape.txt"); fileExists(outside) {
				t.Fatalf("file escaped to %s", outside)
			}
			if _, err := os.Lstat(filepath.Join(dir, "link")); err == nil {
				t.Fatal("link entry was created")
			}
		})
	}
}

func TestUnpackIsRepeatable(t *testing.T) {
	data := pack(t, JarFiles([]byte("jar"), map[string]string{"A": "1"}))
	dir := t.TempDir()
	for i := 0; i < 2; i++ {
		if err := Unpack(gunzip(t, data), dir); err != nil {
			t.Fatalf("round %d: %v", i, err)
		}
	}
}

func TestReadFile(t *testing.T) {
	data := pack(t, JarFiles([]byte("jar"), map[string]string{"APP_PORT": "18091"}))
	got, err := ReadFile(gunzip(t, data), EnvFile)
	if err != nil || string(got) != "APP_PORT=18091\n" {
		t.Fatalf("ReadFile: %v %q", err, got)
	}
	if _, err := ReadFile(gunzip(t, data), "missing.env"); err == nil {
		t.Fatal("want an error for a missing file")
	}
}

func TestEnvRoundTrip(t *testing.T) {
	text := "# comment\r\n\r\nAPP_PORT=18091\r\nAPP_NAME=demo app  \r\nEMPTY=\r\n"
	kv, err := ParseEnv([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	want := []KV{{Key: "APP_PORT", Value: "18091"}, {Key: "APP_NAME", Value: "demo app"}, {Key: "EMPTY", Value: ""}}
	if !reflect.DeepEqual(kv, want) {
		t.Fatalf("got %+v want %+v", kv, want)
	}
	if _, err := ParseEnv([]byte("APP_PORT\n")); err == nil {
		t.Fatal("want an error for a line without '='")
	}
	if got := string(FormatEnv(map[string]string{"B": "2", "A": "1"})); got != "A=1\nB=2\n" {
		t.Fatalf("FormatEnv is not sorted: %q", got)
	}
}

func TestFileName(t *testing.T) {
	if got := FileName("demo", "1.0.0"); got != "demo@1.0.0.tar.gz" {
		t.Fatalf("FileName: %q", got)
	}
	app, version, err := ParseFileName("demo@1.0.0.tar.gz")
	if err != nil || app != "demo" || version != "1.0.0" {
		t.Fatalf("ParseFileName: %v %q %q", err, app, version)
	}
	for _, bad := range []string{"README.md", "demo.tar.gz", "@1.0.0.tar.gz", "demo@.tar.gz", "demo@1.0.0.zip"} {
		if _, _, err := ParseFileName(bad); err == nil {
			t.Errorf("%q: want an error", bad)
		}
	}
}

func TestPackIsReproducible(t *testing.T) {
	// 同样的内容必须得到同样的 sha256，制品才能按内容去重、按摘要核对
	files := JarFiles([]byte("jar"), map[string]string{"APP_PORT": "18091"})
	first := sha256.Sum256(pack(t, files))
	second := sha256.Sum256(pack(t, files))
	if hex.EncodeToString(first[:]) != hex.EncodeToString(second[:]) {
		t.Fatalf("same input packed twice differs: %s vs %s", hex.EncodeToString(first[:]), hex.EncodeToString(second[:]))
	}

	tr := tar.NewReader(gunzip(t, pack(t, files)))
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		if hdr.ModTime.Unix() != 0 {
			t.Fatalf("entry %s carries a modification time (%v), output depends on when it was packed", hdr.Name, hdr.ModTime)
		}
	}
}

func fileExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}
