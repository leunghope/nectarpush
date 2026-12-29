# NectarPush Go release image
#
# 构建（上下文必须是仓库根）：
#   docker build -f deploy/Dockerfile.go -t nectarpush-go:local .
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
#     等价 Node 镜像 entrypoint 里的 `prisma migrate deploy`，因此不需要 Prisma CLI；
#   - 空库首启建 root 由 cmd/np/main.go 的 apidb.SeedRoot 完成，等价 Node 的
#     SeedService.onModuleInit，同样不需要 Node；
#   - exit-on-error 的迁移/种子直接跑在 PID 1（二进制自己），不需要 docker-entrypoint.sh。
#
# 对外契约与 deploy/Dockerfile（Node 版，保留用于回滚）保持一致，compose 依赖这些：
#   PORT=3000、DATABASE_URL=file:/data/nectarpush.db 默认、VOLUME /data、EXPOSE 3000、
#   HEALTHCHECK 打 /api/health、ARG APP_VERSION / ARG GIT_COMMIT 注入并暴露为 ENV
#   （/api/version 读它们）；TZ 由 compose 注入，镜像内必须有 tzdata。
#   Node 版是 root 用户且挂载 /data，这里同样保持 root：改非 root 会引入命名卷属主问题，
#   属于另一个改动（需要在 compose/entrypoint 侧一起处理），不在本任务范围内。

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
# go:embed 只能嵌模块内的文件：把阶段 1 的产物放进 internal/web/dist。
# Match make web. Run the generator on BUILDPLATFORM before cross-compiling.
COPY --from=web /src/apps/web/dist/ ./internal/web/dist/
COPY --from=web /tmp/np-version /tmp/np-version
RUN --mount=type=cache,target=/root/.cache/go-build \
    test -s internal/web/dist/index.html \
 && go run ./internal/web/genmeta internal/web/dist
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
#   mkdir /data     —— DATABASE_URL 指向 file:/data/...，宿主机不挂卷时也要能建库。
RUN apk add --no-cache ca-certificates tzdata \
 && mkdir -p /data
COPY --from=build /out/np /app/np
# 发布时由 CI 注入（tag 名 / commit sha）；本地构建不传时 Go 二进制回退到内置版本号。
ARG APP_VERSION=""
ARG GIT_COMMIT=""
ENV PORT=3000 \
    DATABASE_URL=file:/data/nectarpush.db \
    APP_VERSION=${APP_VERSION} \
    GIT_COMMIT=${GIT_COMMIT}
WORKDIR /app
VOLUME ["/data"]
EXPOSE 3000
# 与 Node 版同参数；busybox wget 自带，不额外装 curl。
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s --retries=3 \
  CMD wget -qO- http://127.0.0.1:${PORT}/api/health >/dev/null || exit 1
# 直接以二进制为 PID 1：迁移/种子在 ListenAndServe 之前完成，失败即非 0 退出，
# 与 Node entrypoint 的 `set -e` + prisma migrate deploy 行为一致。
# `docker run <img> migrate` 仍然可用（cmd/np 保留 migrate 子命令）。
ENTRYPOINT ["/app/np"]
