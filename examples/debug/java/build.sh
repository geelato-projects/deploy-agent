#!/usr/bin/env bash
# 重新构建 Java 示例制品并更新 job.json 的 sha256 / size（需要 JDK 11+）
set -euo pipefail
cd "$(dirname "$0")"

command -v javac >/dev/null || { echo "需要 JDK 11+（javac/jar）" >&2; exit 1; }
rm -rf build && mkdir -p build/classes build/release
javac -encoding UTF-8 --release 11 -d build/classes App.java
printf 'Main-Class: App\n' > build/MANIFEST.MF
jar --create --file build/release/app.jar --manifest build/MANIFEST.MF -C build/classes .
cp run.env build/release/run.env

tar --sort=name --mtime='UTC 2026-01-01' --owner=0 --group=0 --numeric-owner \
  -czf artifact.tar.gz -C build/release app.jar run.env

sha=$(sha256sum artifact.tar.gz | awk '{print $1}')
size=$(stat -c%s artifact.tar.gz)
sed -i -E "s/(\"sha256\": \")[0-9a-f]{64}\"/\1${sha}\"/; s/(\"size\": )[0-9]+/\1${size}/" job.json
rm -rf build
echo "artifact.tar.gz sha256=${sha} size=${size}"
