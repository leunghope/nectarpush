# NectarPush Go release image
#
# 构建（上下文必须是仓库根）：
#   docker build -f deploy/Dockerfile.go -t nectarpush-go:local .
# 多架构（amd64 / arm64）可用 BuildKit/buildx（分架构原生构建或交叉构建）：
#   docker buildx build --platform linux/amd64,linux/arm64 \
#     -f deploy/Dockerfile.go --build-arg APP_VERSION=<version> --build-arg GIT_COMMIT=<sha> \
#     -t nectarpush-go:multi .
# 双架构产物需推送 registry 或输出 OCI 归档；`--load` 只接受单平台镜像。
#
# 三个阶段：
#   1) web     —— node:22-alpine + pnpm 10.30.3：构建 SPA，产出 apps/web/dist
#   2) build   —— golang:1.27-alpine：用 CGO_ENABLED=0 编译静态二进制；
#                 //go:embed all:dist 要求 SPA 在模块内，所以阶段 1 的产物拷进
#                 apps/api-go/internal/web/dist（等价 `make web`）
#   3) runtime —— alpine:3.21 + ca-certificates/tzdata + 单个静态二进制
#
# 运行镜像里为什么没有 node / pnpm / prisma / entrypoint 脚本：
#   - SPA 由 internal/web/embed.go 的 `//go:embed all:dist` 编进二进制，
#     不需要旁挂 dist 目录，也不需要 Node 运行时；
#   - 数据库迁移 SQL 由 internal/db/migrate.go 的 `//go:embed migrations/*.sql`
#     编进二进制，cmd/np/main.go 启动时自己执行 migrateOnStartup（Prisma 兼容记账），
#     等价历史 Prisma migration 账本，因此不需要 Prisma CLI；
#   - 空库首启建 root 由 cmd/np/main.go 的 apidb.SeedRoot 完成，等价 Node 的
#     SeedService.onModuleInit，同样不需要 Node；
#   - exit-on-error 的迁移/种子直接跑在 PID 1（二进制自己），不需要外部 entrypoint 脚本。
#
# 对外契约保持稳定，compose 依赖这些：
#   PORT=3000、DATABASE_URL=file:/data/nectarpush.db 默认、VOLUME /data、EXPOSE 3000、
#   HEALTHCHECK 打 /api/health、ARG APP_VERSION / ARG GIT_COMMIT 注入并暴露为 ENV
#   （/api/version 读它们）；TZ 由 compose 注入，镜像内必须有 tzdata。
#   Go 正式镜像在运行阶段创建固定非零 UID/GID 10001:10001，只给 /data 最小写权限；
#   Node 后端与历史回滚入口已移除，不再提供 root 运行或版本回切语义。
#   数据挂载与恢复的属主处理见 docs/DEPLOYMENT.md；启动时绝不递归改权或重建空库。
#   运行时支持只读根文件系统（compose: read_only: true），仅 /data 持久可写、/tmp 用 tmpfs，
#   默认 ENTRYPOINT 的 Go 二进制即 PID 1。

# ---------- 阶段 1：构建 Web SPA ----------
# 固定在 BUILDPLATFORM 上构建：SPA 产物（html/js/css）与目标架构无关，
# CI 做 amd64/arm64 多架构构建时不会用 QEMU 模拟跑一遍 vite build。
FROM --platform=$BUILDPLATFORM node:22-alpine AS web
WORKDIR /src
# pnpm 版本与根 package.json 的 packageManager 锁死，避免浮动版本改变 lockfile 解析。
RUN npm install -g pnpm@10.30.3
# 只复制前端工作区清单。共享锁文件仍可包含其他工作区的记录。
COPY package.json pnpm-lock.yaml pnpm-workspace.yaml ./
COPY apps/web/package.json apps/web/package.json
COPY packages/shared/package.json packages/shared/package.json
# web... 包含其工作区依赖 @nectarpush/shared。
RUN pnpm install --frozen-lockfile --filter web...
COPY packages/shared/src packages/shared/src
COPY apps/web apps/web
RUN node -p 'require("./package.json").version.trim()' > /tmp/np-version \
 && pnpm --filter web build

# ---------- 阶段 2：编译 Go 静态二进制 ----------
# 固定在 BUILDPLATFORM 上跑编译器，配合 TARGETOS/TARGETARCH 交叉编译：
# CI 的 buildx 多架构构建（amd64/arm64）无需 QEMU 模拟，普通 `docker build` 也照常工作。
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
WORKDIR /src
# 依赖清单单独一层：改 Go 源码时可复用 module cache。
COPY apps/api-go/go.mod apps/api-go/go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download
COPY apps/api-go/api ./api
COPY apps/api-go/cmd ./cmd
COPY apps/api-go/internal ./internal
# go:embed 只能嵌模块内的文件：先保留带 manifest 的 Web 构建源，校验后
# 复制到 internal/web/dist（不复制 manifest），再由 genmeta record 生成嵌入元数据。
# 与 apps/api-go/Makefile 的 web 目标保持同一流程，在 BUILDPLATFORM 上执行。
COPY --from=web /src/apps/web/dist/ /tmp/web-dist/
COPY --from=web /tmp/np-version /tmp/np-version
RUN --mount=type=cache,target=/root/.cache/go-build \
    test -s /tmp/web-dist/index.html \
 && go run ./internal/web/genmeta verify --source /tmp/web-dist \
 && rm -rf internal/web/dist \
 && mkdir -p internal/web/dist \
 && touch internal/web/dist/.gitkeep \
 && cp -R /tmp/web-dist/. internal/web/dist/ \
 && rm -f internal/web/dist/.np-build-manifest.json \
 && go run ./internal/web/genmeta record --source /tmp/web-dist --dest internal/web/dist
ARG TARGETOS=linux
ARG TARGETARCH
# CGO_ENABLED=0：modernc.org/sqlite 是纯 Go 实现，产出静态二进制，
# 运行镜像因此不需要 glibc/musl 兼容层，alpine 可直接执行。
# -trimpath -s -w 与 apps/api-go/Makefile 的 build 目标一致（去调试符号与宿主路径）。
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    version=$(cat /tmp/np-version) && test -n "$version" \
 && CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH:-$(go env GOHOSTARCH)} \
    go build -trimpath -ldflags "-s -w -X main.defaultVersion=$version" -o /out/np ./cmd/np

# ---------- 阶段 3：运行镜像 ----------
FROM alpine:3.21 AS runtime
# 一个 RUN 装齐运行时依赖，避免额外层：
#   ca-certificates —— 出站 HTTPS（Telegram/Discord/飞书/Bark/邮件 SMTP）要校验服务端证书；
#   tzdata          —— compose 注入 TZ=Asia/Shanghai，缺 zoneinfo 时 Go 回退 UTC；
#   nectarpush      —— 运行阶段专用系统组/用户，固定 UID/GID 10001:10001；
#   /data           —— DATABASE_URL 指向 file:/data/...，属主 10001:10001，权限 0750。
RUN apk add --no-cache ca-certificates tzdata \
 && addgroup -S -g 10001 nectarpush \
 && adduser -S -D -H -u 10001 -G nectarpush -s /sbin/nologin nectarpush \
 && mkdir -p /data /app \
 && chown 10001:10001 /data \
 && chmod 0750 /data
COPY --from=build --chown=0:0 /out/np /app/np
# 发布时由 CI 注入（tag 名 / commit sha）；本地构建不传时 Go 二进制回退到内置版本号。
ARG APP_VERSION=""
ARG GIT_COMMIT=""
ENV PORT=3000 \
    DATABASE_URL=file:/data/nectarpush.db \
    TMPDIR=/tmp \
    APP_VERSION=${APP_VERSION} \
    GIT_COMMIT=${GIT_COMMIT}
WORKDIR /app
VOLUME ["/data"]
EXPOSE 3000
# 与 Node 版同参数；busybox wget 自带，不额外装 curl。
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s --retries=3 \
  CMD wget -qO- http://127.0.0.1:${PORT}/api/health >/dev/null || exit 1
# 直接以二进制为 PID 1：迁移/种子在 ListenAndServe 之前完成，失败即非 0 退出，
# 启动迁移失败即非零退出，与严格的 entrypoint 语义一致。
# `docker run <img> migrate` 仍然可用（cmd/np 保留 migrate 子命令）。
USER 10001:10001
ENTRYPOINT ["/app/np"]
