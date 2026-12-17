# restockd image: Vue UI built once, Go binary cross-compiled per target arch (no QEMU for the build).
FROM --platform=$BUILDPLATFORM node:22-alpine AS web
WORKDIR /src/web
COPY web/package.json web/package-lock.json ./
RUN npm ci
COPY web/ ./
RUN npm run build

FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
ARG TARGETOS TARGETARCH
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=web /src/web/dist ./web/dist
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -tags with_quic,with_utls -ldflags "-s -w -X github.com/genguzzz/restockd/internal/updater.Version=${VERSION}" -o /out/restockd ./cmd/restockd

FROM alpine:3.22
RUN apk add --no-cache ca-certificates tzdata \
 && adduser -D -H -u 10001 restockd \
 && install -d -o restockd -g restockd -m 700 /data
COPY --from=build /out/restockd /usr/local/bin/restockd
USER restockd
# supervise 托管服务进程：界面里一键升级时下载新版本到 /data/upgrade/bin 并重启服务，失败自动回滚；
# 拉了更新的镜像则用镜像自带的版本。不需要 docker.sock 或 root。
ENV RESTOCKD_LISTEN=0.0.0.0:8080 RESTOCKD_DATA=/data RESTOCKD_CONTAINER=1
VOLUME /data
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s CMD wget -qO /dev/null http://127.0.0.1:8080/ || exit 1
ENTRYPOINT ["restockd", "supervise"]
