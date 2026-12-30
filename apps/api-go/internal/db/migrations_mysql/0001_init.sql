-- NectarPush MySQL 8.4 权威 schema（独立迁移，不复用 SQLite _prisma_migrations）。
-- 时间戳为 Unix 毫秒 BIGINT；表名/列名保持与 SQLite 一致的大小写。
-- 字符串使用 utf8mb4_0900_bin（区分大小写、NO PAD）以贴近 SQLite BINARY 比较语义。

CREATE TABLE IF NOT EXISTS `User` (
  `id` BIGINT NOT NULL AUTO_INCREMENT,
  `username` VARCHAR(255) NOT NULL,
  `displayName` VARCHAR(255) NOT NULL,
  `passwordHash` TEXT NULL,
  `role` VARCHAR(64) NOT NULL DEFAULT 'user',
  `status` VARCHAR(64) NOT NULL DEFAULT 'active',
  `email` VARCHAR(255) NULL,
  `defaultChannel` VARCHAR(255) NULL,
  `accessToken` TEXT NULL,
  `mustChangePassword` BOOLEAN NOT NULL DEFAULT FALSE,
  `allowSendEmailToOthers` BOOLEAN NOT NULL DEFAULT FALSE,
  `allowSaveMessage` BOOLEAN NOT NULL DEFAULT TRUE,
  `sessionsRevokedAt` BIGINT NULL,
  `deletedAt` BIGINT NULL,
  `createdAt` BIGINT NOT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `User_email_key` (`email`),
  UNIQUE KEY `User_username_key` (`username`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS `OAuthBinding` (
  `id` BIGINT NOT NULL AUTO_INCREMENT,
  `userId` BIGINT NOT NULL,
  `provider` VARCHAR(64) NOT NULL,
  `oauthId` VARCHAR(255) NOT NULL,
  `createdAt` BIGINT NOT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `OAuthBinding_provider_oauthId_key` (`provider`, `oauthId`),
  KEY `OAuthBinding_userId_idx` (`userId`),
  CONSTRAINT `OAuthBinding_userId_fkey` FOREIGN KEY (`userId`) REFERENCES `User` (`id`) ON DELETE CASCADE ON UPDATE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS `Channel` (
  `id` BIGINT NOT NULL AUTO_INCREMENT,
  `ownerId` BIGINT NOT NULL,
  `name` VARCHAR(255) NOT NULL,
  `type` VARCHAR(64) NOT NULL,
  `description` TEXT NULL,
  `enabled` BOOLEAN NOT NULL DEFAULT TRUE,
  `config` TEXT NOT NULL DEFAULT ('{}'),
  `accessToken` TEXT NULL,
  `createdAt` BIGINT NOT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `Channel_ownerId_name_key` (`ownerId`, `name`),
  KEY `Channel_ownerId_type_idx` (`ownerId`, `type`),
  CONSTRAINT `Channel_ownerId_fkey` FOREIGN KEY (`ownerId`) REFERENCES `User` (`id`) ON DELETE RESTRICT ON UPDATE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS `Message` (
  `id` BIGINT NOT NULL AUTO_INCREMENT,
  `ownerId` BIGINT NOT NULL,
  `uuid` VARCHAR(128) NOT NULL,
  `title` TEXT NULL,
  `description` TEXT NULL,
  `content` TEXT NULL,
  `url` TEXT NULL,
  `channelName` VARCHAR(255) NOT NULL,
  `channelType` VARCHAR(64) NOT NULL,
  `to` TEXT NULL,
  `renderMode` VARCHAR(64) NOT NULL DEFAULT 'markdown',
  `status` VARCHAR(64) NOT NULL DEFAULT 'pending',
  `channelId` BIGINT NULL,
  `createdAt` BIGINT NOT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `Message_uuid_key` (`uuid`),
  KEY `Message_ownerId_createdAt_idx` (`ownerId`, `createdAt`),
  KEY `Message_status_idx` (`status`),
  CONSTRAINT `Message_ownerId_fkey` FOREIGN KEY (`ownerId`) REFERENCES `User` (`id`) ON DELETE RESTRICT ON UPDATE CASCADE,
  CONSTRAINT `Message_channelId_fkey` FOREIGN KEY (`channelId`) REFERENCES `Channel` (`id`) ON DELETE SET NULL ON UPDATE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS `MessageDelivery` (
  `id` BIGINT NOT NULL AUTO_INCREMENT,
  `messageId` BIGINT NOT NULL,
  `channelId` BIGINT NULL,
  `channelName` VARCHAR(255) NOT NULL,
  `status` VARCHAR(64) NOT NULL DEFAULT 'pending',
  `latencyMs` BIGINT NULL,
  `error` TEXT NULL,
  `createdAt` BIGINT NOT NULL,
  PRIMARY KEY (`id`),
  KEY `MessageDelivery_messageId_idx` (`messageId`),
  CONSTRAINT `MessageDelivery_messageId_fkey` FOREIGN KEY (`messageId`) REFERENCES `Message` (`id`) ON DELETE CASCADE ON UPDATE CASCADE,
  CONSTRAINT `MessageDelivery_channelId_fkey` FOREIGN KEY (`channelId`) REFERENCES `Channel` (`id`) ON DELETE SET NULL ON UPDATE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS `Webhook` (
  `id` BIGINT NOT NULL AUTO_INCREMENT,
  `ownerId` BIGINT NOT NULL,
  `name` VARCHAR(255) NOT NULL,
  `link` VARCHAR(768) NOT NULL,
  `targetChannel` VARCHAR(255) NOT NULL,
  `enabled` BOOLEAN NOT NULL DEFAULT TRUE,
  `extractRule` TEXT NOT NULL DEFAULT ('{}'),
  `constructRule` TEXT NOT NULL DEFAULT ('{}'),
  `createdAt` BIGINT NOT NULL,
  PRIMARY KEY (`id`),
  UNIQUE KEY `Webhook_link_key` (`link`),
  UNIQUE KEY `Webhook_ownerId_name_key` (`ownerId`, `name`),
  CONSTRAINT `Webhook_ownerId_fkey` FOREIGN KEY (`ownerId`) REFERENCES `User` (`id`) ON DELETE RESTRICT ON UPDATE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS `Option` (
  `key` VARCHAR(255) NOT NULL,
  `value` TEXT NOT NULL,
  PRIMARY KEY (`key`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;

CREATE TABLE IF NOT EXISTS `EmailCode` (
  `id` BIGINT NOT NULL AUTO_INCREMENT,
  `email` VARCHAR(255) NOT NULL,
  `code` VARCHAR(255) NOT NULL,
  `purpose` VARCHAR(64) NOT NULL,
  `token` VARCHAR(255) NULL,
  `used` BOOLEAN NOT NULL DEFAULT FALSE,
  `expiresAt` BIGINT NOT NULL,
  `createdAt` BIGINT NOT NULL,
  PRIMARY KEY (`id`),
  KEY `EmailCode_email_purpose_idx` (`email`, `purpose`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin;
