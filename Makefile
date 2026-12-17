# restockd 构建：先构建前端再内嵌进 Go 二进制
GOOS ?= linux
GOARCH ?= amd64
BIN := bin/restockd-$(GOOS)-$(GOARCH)
# 版本号写进二进制：发布用 tag（vX.Y.Z），本地构建用 git describe（如 v0.2.0-3-gabc1234）
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
# 内置 sing-box 需要的构建标签：QUIC（Hysteria2、TUIC）与 uTLS（REALITY、指纹）；与 proxypool.BuildTags 一致
TAGS := with_quic,with_utls
LDFLAGS := -s -w -X github.com/genguzzz/restockd/internal/updater.Version=$(VERSION)

.PHONY: web build gobuild test run notes

web:
	cd web && npm ci && npm run build

gobuild:
	CGO_ENABLED=0 GOOS=$(GOOS) GOARCH=$(GOARCH) go build -trimpath -tags "$(TAGS)" -ldflags "$(LDFLAGS)" -o $(BIN) ./cmd/restockd

build: web gobuild

test:
	go test -race -tags "$(TAGS)" ./...
	cd web && npm run test

run:
	RESTOCKD_PASSWORD=$${RESTOCKD_PASSWORD:-dev} go run -tags "$(TAGS)" ./cmd/restockd -debug

# 发布说明：CHANGELOG.md 里 ## $(VERSION) 一节（没有就失败，先写更新日志再打 tag）
notes:
	@awk -v v="$(VERSION)" '$$0 ~ "^## "v"( |$$)" {on=1; next} on && /^## / {exit} on {print}' CHANGELOG.md > NOTES.md
	@grep -q '[^[:space:]]' NOTES.md || (echo "CHANGELOG.md 里没有 ## $(VERSION) 的内容" >&2; rm -f NOTES.md; exit 1)
