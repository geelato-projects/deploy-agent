#!/usr/bin/env bash
# 重新构建 Go 示例制品并更新 job.json 的 sha256 / size
# 默认目标 linux/amd64（WSL/Linux 可直接运行）；可用 TARGET_OS/TARGET_ARCH 覆盖
set -euo pipefail
cd "$(dirname "$0")"

command -v go >/dev/null || { echo "需要 Go 1.22+" >&2; exit 1; }
rm -rf build && mkdir -p build/release
GOOS="${TARGET_OS:-linux}" GOARCH="${TARGET_ARCH:-amd64}" CGO_ENABLED=0 \
  go build -trimpath -ldflags '-s -w' -o build/release/app .

chmod 755 build/release/app
cp run.env build/release/run.env

# Windows 文件系统/Git Bash 下 chmod 可能不保留可执行位，打包时用 --mode 显式写入 0755
tar --sort=name --mtime='UTC 2026-01-01' --owner=0 --group=0 --numeric-owner \
  --mode='u=rwx,go=rx' -czf artifact.tar.gz -C build/release app run.env

sha=$(sha256sum artifact.tar.gz | awk '{print $1}')
size=$(stat -c%s artifact.tar.gz)
sed -i -E "s/(\"sha256\": \")[0-9a-f]{64}\"/\1${sha}\"/; s/(\"size\": )[0-9]+/\1${size}/" job.json
rm -rf build
echo "artifact.tar.gz sha256=${sha} size=${size}"
