package db

// 首次启动种子（stage 5 / T5.9）：Node 侧 SeedService 的 Go 等价物。
//
// Node 在 NestJS 的 OnModuleInit 里跑 seedRoot()：库里没有任何 role='root'
// 的用户时建 root/123456，首登强制改密。Go 侧必须在迁移之后、开始监听之前做
// 同样的事，否则空库首启后 e2e 的 root/123456 登录必然 401（T5.0 的实测失败）。
//
// 密码哈希由调用方注入（main 传 internal/http.HashPassword）：internal/http
// 已经 import 本包，这里反向 import 会成环；而 scrypt 实现只能有一份，不能
// 为了省一个参数再写一遍。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// PasswordHasher derives the stored password format "<salt_hex>.<hash_hex>"
// (scrypt N=16384 r=8 p=1 keyLen=64, Node's hashPassword). It is injected so
// that this package keeps the single scrypt implementation in internal/http
// without creating an import cycle.
type PasswordHasher func(password string) (string, error)

const (
	// SeedRootUsername / SeedRootPassword are the documented first-boot
	// credentials (AGENTS.md §4 首次启动). Scope note: they mirror Node's
	// SeedService, which hardcodes the same values.
	SeedRootUsername = "root"
	SeedRootPassword = "123456"

	// seedRootLogMessage records the bootstrap without ever printing the
	// default password: logs are collected by operators, CI and support
	// bundles, so the initial credential must not appear in plaintext. The
	// password itself remains the documented first-boot credential and the
	// mustChangePassword flag still forces a change on first login.
	seedRootLogMessage = "首次启动：已创建 root 账号（默认初始密码不写入日志，首登强制改密）"
)

// SeedRoot creates the bootstrap root account when the database has none.
//
// Semantics are copied from apps/api/src/prisma/seed.service.ts:
//
//   - the guard is "does any user with role='root' exist", NOT username='root':
//     a renamed root account (or a soft-deleted one, which Prisma's
//     findFirst({where:{role:'root'}}) also returns) means seeding already ran;
//   - the created row is root/root with the default password hash,
//     mustChangePassword=true, allowSendEmailToOthers=true,
//     allowSaveMessage=true; every other column keeps its schema default
//     (status='active', email/accessToken/sessionsRevokedAt/deletedAt NULL);
//   - createdAt is written explicitly as Unix milliseconds. All DateTime
//     columns in this schema are INTEGER milliseconds and the schema's
//     DEFAULT CURRENT_TIMESTAMP is historical Prisma residue: letting SQLite
//     fill it stores a text timestamp that the Node side cannot read.
//
// It is idempotent, so every restart is safe. A nil database or hasher is a
// programming error and fails instead of silently skipping the bootstrap.
func SeedRoot(ctx context.Context, database *sql.DB, hashPassword PasswordHasher) error {
	if database == nil {
		return errors.New("db: SeedRoot requires a database")
	}
	if hashPassword == nil {
		return errors.New("db: SeedRoot requires a password hasher")
	}

	queries := ForDB(database)

	// Node: prisma.user.findFirst({ where: { role: 'root' } }). Any row at all
	// (sql.ErrNoRows means "none") short-circuits the bootstrap.
	_, err := queries.GetRootUser(ctx)
	switch {
	case err == nil:
		return nil
	case !errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("db: look up existing root user: %w", err)
	}

	passwordHash, err := hashPassword(SeedRootPassword)
	if err != nil {
		return fmt.Errorf("db: hash default root password: %w", err)
	}

	_, err = queries.CreateUser(ctx, CreateUserParams{
		Username:               SeedRootUsername,
		DisplayName:            SeedRootUsername,
		PasswordHash:           sql.NullString{String: passwordHash, Valid: true},
		Role:                   "root",
		Email:                  sql.NullString{},
		MustChangePassword:     true,
		AllowSendEmailToOthers: true,
		AllowSaveMessage:       true,
		CreatedAt:              time.Now().UnixMilli(),
	})
	if err != nil {
		return fmt.Errorf("db: create root user: %w", err)
	}

	// Same message and no extra attributes: Node logs this sentence alone, and
	// the parity evidence quotes it verbatim.
	slog.Info(seedRootLogMessage)
	return nil
}
