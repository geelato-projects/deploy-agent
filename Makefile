# Geelato Deploy/Ops Agent Makefile
#
# 用法:
#   make deploy-agent        - 构建当前平台
#   make deploy-agent-linux  - 交叉编译 Linux amd64 + arm64
#   make test-deploy         - 跑单元测试
#   make vet-deploy          - 静态检查
#   make demo                - 本地跑一遍部署 + 运维最小闭环
#   make tidy                - 整理依赖
#   make clean               - 清理产物

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
BUILD_TIME := $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -s -w \
    -X 'github.com/geelato/deploy-agent/internal/version.Version=$(VERSION)' \
    -X 'github.com/geelato/deploy-agent/internal/version.BuildTime=$(BUILD_TIME)'

GOFLAGS := -trimpath -ldflags="$(LDFLAGS)"
DIST    ?= dist

.PHONY: all deploy-agent deploy-agent-linux tidy test fmt vet clean deploy-agent-windows test-deploy vet-deploy demo

all: deploy-agent

## 构建 Agent（当前平台）
deploy-agent:
	@mkdir -p $(DIST)
	go build $(GOFLAGS) -o $(DIST)/deploy-agent ./cmd/deploy-agent

## 交叉编译（Linux amd64 + arm64）
deploy-agent-linux:
	@mkdir -p $(DIST)
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build $(GOFLAGS) -o $(DIST)/deploy-agent-linux-amd64 ./cmd/deploy-agent
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build $(GOFLAGS) -o $(DIST)/deploy-agent-linux-arm64 ./cmd/deploy-agent

## 交叉编译 Windows amd64
deploy-agent-windows:
	@mkdir -p $(DIST)
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build $(GOFLAGS) -o $(DIST)/deploy-agent-windows-amd64.exe ./cmd/deploy-agent

## 整理依赖
tidy:
	go mod tidy

## 跑测试
test-deploy:
	go test ./cmd/deploy-agent/... ./internal/deploy/... ./pkg/... -count=1

## 格式化
fmt:
	gofmt -s -w .

## 静态检查
vet-deploy:
	go vet ./cmd/deploy-agent/... ./internal/deploy/... ./pkg/...

## 清理产物
clean:
	rm -rf $(DIST)/

## 本地跑一遍部署 + 运维最小闭环
demo:
	go run ./cmd/deploy-agent demo
