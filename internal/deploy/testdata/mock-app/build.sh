#!/usr/bin/env bash
# 重新构建模拟 jar（需要 JDK 11+）
set -euo pipefail
cd "$(dirname "$0")"

rm -rf build
mkdir -p build/classes
javac -encoding UTF-8 --release 11 -d build/classes MockApp.java
jar --create --file app.jar --main-class MockApp -C build/classes .
rm -rf build
ls -la app.jar
