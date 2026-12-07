-- 0024 机器分享邀请链接表（plan 06 机器分享·降级 B 承接）。
-- pending 邀请链接：明文 token = 32 字节 CSPRNG（base64url，不可猜），**DB 只存 sha256 hash**
-- （泄库不可反推），明文仅出现在分享者复制的链接里。绑 share_id + grantee_phone、必到期、单次、可撤销。
-- 承接是事务：校验 hash → 未过期/未用满/未撤销 → 校验登录账号 phone 与 grantee_phone 一致（/v1/me）
-- → claimed_by/claimed_at 写入 + used_count+1 + 回填 machine_shares.grantee_account + grant pending→active。
--
-- GTID-safe（同 0023）：常量 DEFAULT / NOW(6) / NULL / utf8mb4 / CREATE IF NOT EXISTS。
-- 改本表加列须同步 share_repo_mysql.go 的 INSERT/VALUES/args 与 SELECT/Scan。

CREATE TABLE IF NOT EXISTS machine_share_invites (
  token_hash      VARCHAR(191) PRIMARY KEY,                 -- sha256(明文 token)，DB 只存 hash
  share_id        VARCHAR(191) NOT NULL,                    -- 绑定的 machine_shares.id
  sharer_account  VARCHAR(191) NOT NULL,                    -- 冗余便于限频/审计
  grantee_phone   VARCHAR(32)  NOT NULL DEFAULT '',         -- 目标号（承接时校验一致）
  expires_at      DATETIME(6)  NOT NULL,                    -- 必到期（默认 7d，走配置）
  max_uses        INT          NOT NULL DEFAULT 1,          -- 单次（=1）
  used_count      INT          NOT NULL DEFAULT 0,
  claimed_by      VARCHAR(191) NOT NULL DEFAULT '',         -- 承接者 user_id（注册后回填）
  claimed_at      DATETIME(6)  NULL,
  revoked         TINYINT(1)   NOT NULL DEFAULT 0,
  created_at      DATETIME(6)  NOT NULL DEFAULT NOW(6),
  KEY idx_invite_share  (share_id),
  KEY idx_invite_sharer (sharer_account, revoked),
  KEY idx_invite_phone  (grantee_phone)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
