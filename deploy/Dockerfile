# syntax=docker/dockerfile:1
# 构建上下文为仓库根目录：docker build -f deploy/Dockerfile .

FROM --platform=$BUILDPLATFORM node:24-alpine AS web
WORKDIR /src/web
ENV npm_config_cache=/cache/npm
COPY web/package.json web/pnpm-lock.yaml ./
RUN --mount=type=cache,target=/cache npx -y pnpm@12.30.1 install --frozen-lockfile --store-dir /cache/pnpm
COPY web/ ./
RUN npm run build

FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS backend
WORKDIR /src/backend
ENV CGO_ENABLED=0 GOFLAGS=-mod=readonly
COPY backend/go.mod backend/go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY backend/ ./
ARG TARGETOS TARGETARCH
ARG VERSION=dev
ARG COMMIT=unknown
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    set -eu; pkg=github.com/dingding229/ZFrp/backend/internal/version; mkdir -p /out/agents; \
    build() { GOOS=$1 GOARCH=$2 GOARM=6 go build -trimpath -ldflags "-s -w -X $pkg.Version=$VERSION -X $pkg.Commit=$COMMIT" -o "$3" ./cmd/zfrp; }; \
    build "$TARGETOS" "$TARGETARCH" /out/zfrp; \
    GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/zfrp-start ./cmd/zfrp-start; \
    # 供其他架构的设备用安装脚本下载；与镜像相同的架构直接使用 /out/zfrp。
    for arch in amd64 arm64 arm; do \
      if [ "$arch" = "$TARGETARCH" ]; then ln -s /usr/local/bin/zfrp "/out/agents/zfrp-linux-$arch"; \
      else build linux "$arch" "/out/agents/zfrp-linux-$arch"; fi; \
    done

FROM --platform=$BUILDPLATFORM alpine:3.24 AS runtime-files
RUN apk add --no-cache ca-certificates tzdata \
    && addgroup -S -g 10001 zfrp && adduser -S -u 10001 -G zfrp -h /data zfrp \
    && install -d -o zfrp -g zfrp -m 0700 /data /var/lib/zfrp-agent
# 只设置 permitted，不设置 effective：旧模板 cap_drop: ALL 仍可 exec。
FROM --platform=$BUILDPLATFORM alpine:3.24 AS bootstrap-caps
RUN apk add --no-cache libcap-utils
COPY --from=backend /out/zfrp-start /zfrp-start
RUN setcap cap_chown,cap_setpcap=p /zfrp-start && getcap /zfrp-start

# 不在目标平台执行命令；跨架构构建不需要模拟器。
FROM alpine:3.24
COPY --from=runtime-files /etc/passwd /etc/group /etc/
COPY --from=runtime-files /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=runtime-files /usr/share/zoneinfo /usr/share/zoneinfo
COPY --from=runtime-files --chown=10001:10001 --chmod=0700 /data /data
COPY --from=runtime-files --chown=10001:10001 --chmod=0700 /var/lib/zfrp-agent /var/lib/zfrp-agent
COPY --from=bootstrap-caps /zfrp-start /usr/local/bin/zfrp-start
COPY --from=backend /out/zfrp /usr/local/bin/zfrp
COPY --from=backend /out/agents /app/agents
COPY --from=web /src/web/dist /app/web
ENV ZFRP_DATA_DIR=/data ZFRP_WEB_DIR=/app/web ZFRP_AGENT_BIN_DIR=/app/agents
USER 10001:10001
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s --start-interval=1s --retries=3 CMD ["/usr/local/bin/zfrp", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/zfrp-start"]
CMD ["server"]
