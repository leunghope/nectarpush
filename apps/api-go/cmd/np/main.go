// Command np runs the NectarPush Go API server.
//
// T2.1 wires the generated OpenAPI strict server through internal/http, so the
// whole documented route surface is mounted. Unimplemented operations answer
// 501 with the shared error envelope until later stage-2 tasks replace them.
package main

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	apidb "github.com/leunghope/nectarpush/apps/api-go/internal/db"
	apihttp "github.com/leunghope/nectarpush/apps/api-go/internal/http"
)

const (
	defaultPort     = "3000"
	readHeaderLimit = 10 * time.Second
)

// Make and Docker inject the workspace version. Plain go build retains the
// legacy fallback for cross-backend comparisons without a release version.
var defaultVersion = "0.2.0"

func main() {
	// Operational subcommands are explicit; every other invocation starts the
	// API server. `np migrate` remains the Prisma-compatible schema runner.
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "migrate":
			os.Exit(runMigrate(os.Args[2:]))
		case "backup":
			os.Exit(runBackup(os.Args[2:]))
		case "restore":
			os.Exit(runRestore(os.Args[2:]))
		case "migrate-data":
			os.Exit(runMigrateData(os.Args[2:]))
		}
	}

	cfg := apihttp.Config{
		Version:       envOr("APP_VERSION", defaultVersion),
		Commit:        os.Getenv("GIT_COMMIT"),
		DatabaseURL:   os.Getenv("DATABASE_URL"),
		SessionSecret: os.Getenv("SESSION_SECRET"),
		EncryptionKey: os.Getenv("ENCRYPTION_KEY"),
		PublicBaseURL: os.Getenv("PUBLIC_BASE_URL"),
		CORSOrigins:   os.Getenv("CORS_ORIGINS"),
		// Node parses exactly `process.env.TRUST_PROXY === 'true'` (main.ts:56);
		// any other value (including "1") keeps the socket address as the
		// rate-limit key.
		TrustProxy: os.Getenv("TRUST_PROXY") == "true",
	}

	var database *sql.DB
	if cfg.DatabaseURL != "" {
		// DATABASE_URL 显式设置但只有空白时按非法配置拒绝；解析/协议/地址
		// 错误必须在任何本地 SQLite 预检或建库之前失败，绝不能误报成
		// "local SQLite data directory is not writable"，也不能回显 URL。
		engine, _, err := apidb.ParseDatabaseURL(cfg.DatabaseURL)
		if strings.TrimSpace(cfg.DatabaseURL) == "" || err != nil {
			if err == nil {
				err = errors.New("database configuration is blank")
			}
			slog.Error("database configuration rejected; refusing to start", "error", safeConfigError(err))
			os.Exit(exitConfig)
		}
		// 非 root 容器的挂载升级（旧 root 属主目录/卷）必须显式失败：在打开数据库
		// 和迁移之前检查本地 SQLite 文件与父目录可写性。远端库无需本地写权限，
		// 由连接池自行校验。失败时不得碰已有数据或重建空库。
		if engine == apidb.EngineSQLite {
			if err := apidb.CheckLocalSQLiteWritable(cfg.DatabaseURL); err != nil {
				slog.Error("local SQLite data directory is not writable; refusing to start", "error", apidb.SafeDatabaseError(apidb.EngineSQLite, "preflight", err))
				os.Exit(exitFailure)
			}
		}
		db, openedEngine, err := apidb.OpenDatabaseWithEngine(cfg.DatabaseURL)
		if err != nil {
			slog.Error("open database failed; refusing to start", "error", apidb.SafeDatabaseError(engine, "open", err))
			os.Exit(exitFailure)
		}
		engine = openedEngine
		// T5.2: 启动即迁移，等价 Node entrypoint 的 `prisma migrate deploy`。
		// 直接调用进程内的 migrator（T1.3，prisma 兼容记账）而不是起子进程：
		// 单个二进制在空库上也能自己建表。迁移失败必须退出，带着未迁移的
		// schema 起 HTTP 只会把错误推迟到第一个请求。
		if err := migrateOnStartup(db); err != nil {
			slog.Error("database migration failed; refusing to start", "error", apidb.SafeDatabaseError(engine, "migrate", err))
			os.Exit(exitFailure)
		}

		// T5.9: 空库首启建 root 账号，等价 Node SeedService.onModuleInit。
		// 迁移之后、起 HTTP 之前执行：种不出 root 就和迁移失败一样不得带病
		// 启动（否则首登 401 只会推迟到第一个请求）。
		if err := apidb.SeedRoot(context.Background(), db, apihttp.HashPassword); err != nil {
			slog.Error("root account seed failed; refusing to start", "error", apidb.SafeDatabaseError(engine, "seed", err))
			os.Exit(exitFailure)
		}
		slog.Info("database ready", "engine", string(engine))

		if pending, err := unfinished(db); err != nil {
			slog.Error("cannot inspect pending deliveries", "error", apidb.SafeDatabaseError(engine, "inspect pending deliveries", err))
		} else if pending > 0 {
			slog.Warn("unfinished messages detected; no automatic resend", "count", pending)
		}
		database = db
		defer func() { _ = database.Close() }()
	} else {
		// 未设置或显式为空：保留文档化的无数据库模式（/api/health 报
		// database=degraded）。这不是数据库验证通过，生产必须显式配置。
		slog.Warn("DATABASE_URL is not set or empty; starting without a database (migrations skipped; database=degraded)")
	}

	addr := ":" + port()
	var tasks sync.WaitGroup
	srv := &http.Server{
		Addr:              addr,
		Handler:           apihttp.NewServer(cfg, apihttp.Deps{DB: database, Async: &tasks}),
		ReadHeaderTimeout: readHeaderLimit,
	}

	slog.Info("nectarpush api-go listening", "addr", addr)
	stop, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	listen := make(chan error, 1)
	go func() { listen <- srv.ListenAndServe() }()
	select {
	case err := <-listen:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("api-go server stopped", "error", err)
			os.Exit(1)
		}
	case <-stop.Done():
		ctx, done := context.WithTimeout(context.Background(), 10*time.Second)
		defer done()
		// Stop accepting new tasks and let active request handlers finish first.
		if err := srv.Shutdown(ctx); err != nil {
			slog.Warn("HTTP drain incomplete", "error", err)
			return
		}
		if !waitForTasks(ctx, &tasks) {
			slog.Warn("delivery drain timed out")
		}
	}
}

func waitForTasks(ctx context.Context, tasks *sync.WaitGroup) bool {
	done := make(chan struct{})
	go func() { tasks.Wait(); close(done) }()
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}

func unfinished(database *sql.DB) (int, error) {
	n, err := apidb.ForDB(database).CountUnfinishedMessages(context.Background())
	return int(n), err
}

// migrateOnStartup applies the embedded migrations through the connection pool
// the API server is about to use (T5.2). It is the in-process equivalent of the
// Node entrypoint's `prisma migrate deploy`: the binary needs no separate
// migration step, and a database whose recorded history has drifted fails here
// instead of serving broken queries later. The migrator (T1.3) records
// prisma-compatible bookkeeping and is idempotent, so every restart is safe.
func migrateOnStartup(database *sql.DB) error {
	status, err := apidb.ApplyMigrations(context.Background(), database)
	if err != nil {
		return err
	}
	slog.Info("database migrations applied", "applied", status.Applied, "pending", status.Pending)
	return nil
}

// port returns the TCP port from PORT, falling back to the API's historical
// default of 3000 (the value used by both pnpm api and the Docker image).
func port() string {
	if p := os.Getenv("PORT"); p != "" {
		return p
	}
	return defaultPort
}

// envOr returns the environment value or fallback when unset/empty.
func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
