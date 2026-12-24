// Package artifact 定义制品格式：一个 tar.gz，根目录下是运行所需的文件，如 app.jar 与 run.env。
package artifact

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

const (
	// EnvFile 随版本走的公开运行期变量，KEY=VALUE 每行一条
	EnvFile = "run.env"
	// Marker 记录制品 sha256 的标记文件，解包时写进 release 目录
	Marker = ".artifact-sha256"
	// Ext 制品文件扩展名
	Ext = ".tar.gz"
	// Sep 制品文件名里应用与版本之间的分隔符：<app>@<version>.tar.gz
	Sep = "@"
)

// File 制品里的一个文件
type File struct {
	Name       string
	Data       []byte
	Executable bool
}

// KV 一条环境变量
type KV struct {
	Key   string
	Value string
}

// Pack 把文件打成一个 tar.gz。同样的内容一定得到同样的字节，制品的 sha256 可以复现。
func Pack(w io.Writer, files []File) error {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	for _, f := range files {
		mode := int64(0o644)
		if f.Executable {
			mode = 0o755
		}
		if err := tw.WriteHeader(&tar.Header{
			Typeflag: tar.TypeReg,
			Name:     f.Name,
			Size:     int64(len(f.Data)),
			Mode:     mode,
		}); err != nil {
			return err
		}
		if _, err := tw.Write(f.Data); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

// Unpack 把 tar.gz 解到 dir。只接受普通文件与目录：路径穿越、链接条目一律拒绝。
func Unpack(r io.Reader, dir string) error {
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		name, err := entryName(hdr.Name)
		if err != nil {
			return err
		}
		dst := filepath.Join(dir, filepath.FromSlash(name))
		switch hdr.Typeflag {
		case tar.TypeDir:
			err = os.MkdirAll(dst, 0o755)
		case tar.TypeReg:
			err = writeFile(dst, filepath.Dir(dst), tr, hdr.Size, os.FileMode(hdr.Mode&0o777)|0o600)
		default:
			err = fmt.Errorf("entry %q: unsupported type %c", hdr.Name, hdr.Typeflag)
		}
		if err != nil {
			return err
		}
	}
}

// ReadFile 从 tar.gz 流里读出指定名字的文件
func ReadFile(r io.Reader, name string) ([]byte, error) {
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%s not found in artifact", name)
		}
		if err != nil {
			return nil, err
		}
		clean, err := entryName(hdr.Name)
		if err != nil {
			return nil, err
		}
		if hdr.Typeflag != tar.TypeReg || clean != name {
			continue
		}
		if hdr.Size > 64<<20 {
			return nil, fmt.Errorf("%s is too large", name)
		}
		return io.ReadAll(tr)
	}
}

// JarFiles 生成 jar 制品的内容：jar 本体加 run.env
func JarFiles(jar []byte, env map[string]string) []File {
	return []File{
		{Name: "app.jar", Data: jar},
		{Name: EnvFile, Data: FormatEnv(env)},
	}
}

// FormatEnv 把环境变量排版成 run.env，按键排序保证结果稳定
func FormatEnv(env map[string]string) []byte {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(env[k])
		b.WriteByte('\n')
	}
	return []byte(b.String())
}

// ParseEnv 解析 KEY=VALUE 文件，忽略空行与 # 注释
func ParseEnv(data []byte) ([]KV, error) {
	var out []KV
	for no, raw := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return nil, fmt.Errorf("line %d: expected KEY=VALUE", no+1)
		}
		out = append(out, KV{Key: k, Value: strings.TrimSpace(v)})
	}
	return out, nil
}

// FileName 制品文件名
func FileName(app, version string) string {
	return app + Sep + version + Ext
}

// ParseFileName 从制品文件名里取出应用与版本
func ParseFileName(name string) (app, version string, err error) {
	if !strings.HasSuffix(name, Ext) {
		return "", "", fmt.Errorf("%s is not an artifact", name)
	}
	app, version, ok := strings.Cut(strings.TrimSuffix(name, Ext), Sep)
	if !ok || app == "" || version == "" {
		return "", "", fmt.Errorf("%s: expected <app>@<version>%s", name, Ext)
	}
	return app, version, nil
}

// entryName 校验制品内的路径并归一化分隔符：绝对路径、盘符、向上跳转的条目一律拒绝
func entryName(name string) (string, error) {
	name = strings.ReplaceAll(name, "\\", "/")
	if strings.Contains(name, ":") {
		return "", fmt.Errorf("entry %q: drive letters are not allowed", name)
	}
	clean := path.Clean(name)
	if clean == "." || strings.HasPrefix(clean, "/") || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("entry %q: path outside the artifact is not allowed", name)
	}
	return clean, nil
}

func writeFile(dst, dir string, r io.Reader, size int64, mode os.FileMode) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.CopyN(f, r, size); err != nil {
		f.Close()
		return fmt.Errorf("write %s: %w", filepath.Base(dst), err)
	}
	return f.Close()
}
