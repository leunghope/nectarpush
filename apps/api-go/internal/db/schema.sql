-- NectarPush 权威 schema（Go 侧 · Stage 1 / T1.1）
--
-- 本文件是 Prisma 三个迁移全部应用之后的最终态 DDL（非 schema.prisma 的 init 态）：
--   20261108152739_init -> 20261113035000_oauth_bindings -> 20261114160000_rename_custom_to_webhook
-- 直接取自基线库 /tmp/np-baseline.db 的 sqlite_master（只读），逐字节保留表名/列名/引号写法/默认值。
--
-- 内容：8 张业务表（User/OAuthBinding/Channel/Message/MessageDelivery/Webhook/Option/EmailCode）
--       + 13 个显式索引/唯一约束 + 7 个外键。user 表已无 oauthProvider/oauthId（0002 删除并回填至 OAuthBinding）。
-- 不包含：
--   * _prisma_migrations —— 迁移记账表，由 internal/db/migrate.go 在库不存在时创建；
--   * sqlite_sequence —— SQLite 因 AUTOINCREMENT 自动创建，无需也无法手工声明。
-- 注意：DATETIME 列在 Prisma SQLite 中实际存 INTEGER 毫秒时间戳（非文本）。DDL 里的
--       DEFAULT CURRENT_TIMESTAMP 是 Prisma 生成的历史残留（会写文本），业务写入必须显式给 int64 毫秒值。
-- sqlc 依据本文件生成 internal/db/models.go（DATETIME -> int64 / sql.NullInt64，见 sqlc.yaml overrides）。

CREATE TABLE "User" (
    "id" INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
    "username" TEXT NOT NULL,
    "displayName" TEXT NOT NULL,
    "passwordHash" TEXT,
    "role" TEXT NOT NULL DEFAULT 'user',
    "status" TEXT NOT NULL DEFAULT 'active',
    "email" TEXT,
    "defaultChannel" TEXT,
    "accessToken" TEXT,
    "mustChangePassword" BOOLEAN NOT NULL DEFAULT false,
    "allowSendEmailToOthers" BOOLEAN NOT NULL DEFAULT false,
    "allowSaveMessage" BOOLEAN NOT NULL DEFAULT true,
    "sessionsRevokedAt" DATETIME,
    "deletedAt" DATETIME,
    "createdAt" DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE UNIQUE INDEX "User_email_key" ON "User"("email");

CREATE UNIQUE INDEX "User_username_key" ON "User"("username");

CREATE TABLE "OAuthBinding" (
    "id" INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
    "userId" INTEGER NOT NULL,
    "provider" TEXT NOT NULL,
    "oauthId" TEXT NOT NULL,
    "createdAt" DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT "OAuthBinding_userId_fkey" FOREIGN KEY ("userId") REFERENCES "User" ("id") ON DELETE CASCADE ON UPDATE CASCADE
);

CREATE UNIQUE INDEX "OAuthBinding_provider_oauthId_key" ON "OAuthBinding"("provider", "oauthId");

CREATE INDEX "OAuthBinding_userId_idx" ON "OAuthBinding"("userId");

CREATE TABLE "Channel" (
    "id" INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
    "ownerId" INTEGER NOT NULL,
    "name" TEXT NOT NULL,
    "type" TEXT NOT NULL,
    "description" TEXT,
    "enabled" BOOLEAN NOT NULL DEFAULT true,
    "config" TEXT NOT NULL DEFAULT '{}',
    "accessToken" TEXT,
    "createdAt" DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT "Channel_ownerId_fkey" FOREIGN KEY ("ownerId") REFERENCES "User" ("id") ON DELETE RESTRICT ON UPDATE CASCADE
);

CREATE UNIQUE INDEX "Channel_ownerId_name_key" ON "Channel"("ownerId", "name");

CREATE INDEX "Channel_ownerId_type_idx" ON "Channel"("ownerId", "type");

CREATE TABLE "Message" (
    "id" INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
    "ownerId" INTEGER NOT NULL,
    "uuid" TEXT NOT NULL,
    "title" TEXT,
    "description" TEXT,
    "content" TEXT,
    "url" TEXT,
    "channelName" TEXT NOT NULL,
    "channelType" TEXT NOT NULL,
    "to" TEXT,
    "renderMode" TEXT NOT NULL DEFAULT 'markdown',
    "status" TEXT NOT NULL DEFAULT 'pending',
    "channelId" INTEGER,
    "createdAt" DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT "Message_ownerId_fkey" FOREIGN KEY ("ownerId") REFERENCES "User" ("id") ON DELETE RESTRICT ON UPDATE CASCADE,
    CONSTRAINT "Message_channelId_fkey" FOREIGN KEY ("channelId") REFERENCES "Channel" ("id") ON DELETE SET NULL ON UPDATE CASCADE
);

CREATE INDEX "Message_ownerId_createdAt_idx" ON "Message"("ownerId", "createdAt");

CREATE INDEX "Message_status_idx" ON "Message"("status");

CREATE UNIQUE INDEX "Message_uuid_key" ON "Message"("uuid");

CREATE TABLE "MessageDelivery" (
    "id" INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
    "messageId" INTEGER NOT NULL,
    "channelId" INTEGER,
    "channelName" TEXT NOT NULL,
    "status" TEXT NOT NULL DEFAULT 'pending',
    "latencyMs" INTEGER,
    "error" TEXT,
    "createdAt" DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT "MessageDelivery_messageId_fkey" FOREIGN KEY ("messageId") REFERENCES "Message" ("id") ON DELETE CASCADE ON UPDATE CASCADE,
    CONSTRAINT "MessageDelivery_channelId_fkey" FOREIGN KEY ("channelId") REFERENCES "Channel" ("id") ON DELETE SET NULL ON UPDATE CASCADE
);

CREATE INDEX "MessageDelivery_messageId_idx" ON "MessageDelivery"("messageId");

CREATE TABLE "Webhook" (
    "id" INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
    "ownerId" INTEGER NOT NULL,
    "name" TEXT NOT NULL,
    "link" TEXT NOT NULL,
    "targetChannel" TEXT NOT NULL,
    "enabled" BOOLEAN NOT NULL DEFAULT true,
    "extractRule" TEXT NOT NULL DEFAULT '{}',
    "constructRule" TEXT NOT NULL DEFAULT '{}',
    "createdAt" DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT "Webhook_ownerId_fkey" FOREIGN KEY ("ownerId") REFERENCES "User" ("id") ON DELETE RESTRICT ON UPDATE CASCADE
);

CREATE UNIQUE INDEX "Webhook_link_key" ON "Webhook"("link");

CREATE UNIQUE INDEX "Webhook_ownerId_name_key" ON "Webhook"("ownerId", "name");

CREATE TABLE "Option" (
    "key" TEXT NOT NULL PRIMARY KEY,
    "value" TEXT NOT NULL
);

CREATE TABLE "EmailCode" (
    "id" INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
    "email" TEXT NOT NULL,
    "code" TEXT NOT NULL,
    "purpose" TEXT NOT NULL,
    "token" TEXT,
    "used" BOOLEAN NOT NULL DEFAULT false,
    "expiresAt" DATETIME NOT NULL,
    "createdAt" DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX "EmailCode_email_purpose_idx" ON "EmailCode"("email", "purpose");
