-- 0023 机器分享授权表（plan 06 机器分享·诚实版·降级 B）。
-- grant 主表：owner 自主把「以自己身份在这台机上 pair-programming 的权」交给他信任的人。
-- 分享是**独立授权层**——绝不改 machine_tokens.Owner（破坏 BindOwner 防夺取语义）。
--
-- GTID-safe（阿里云 RDS 强一致，见 0008 Error 3775 教训 / 0016 范式）：
--   · 全部常量 DEFAULT（禁表达式 DEFAULT，如 DEFAULT('[]')）；scope JSON 应用层写值；
--   · 时间默认用 NOW(6) 函数默认（RDS 允许，0015/0016 实证）/ NULL；
--   · 无 ON UPDATE → updated 语义应用层写；CREATE TABLE IF NOT EXISTS 幂等 + utf8mb4。
-- 改本表加列须同步 share_repo_mysql.go 的 INSERT/VALUES/args 与 SELECT/Scan（0015 教训）。

CREATE TABLE IF NOT EXISTS machine_shares (
  id              VARCHAR(191) PRIMARY KEY,                 -- shr_<random>
  machine_id      VARCHAR(191) NOT NULL,                    -- 被分享机器
  sharer_account  VARCHAR(191) NOT NULL,                    -- 分享者（必须 = OwnerOf(machine_id)）
  sharer_phone    VARCHAR(32)  NOT NULL DEFAULT '',         -- 分享者手机号（建分享时 /v1/me best-effort 捕获，供 grantee 徽标「来自 xxx」）
  grantee_phone   VARCHAR(32)  NOT NULL DEFAULT '',         -- 目标手机号锚点（承接键）
  grantee_account VARCHAR(191) NOT NULL DEFAULT '',         -- 邀请承接后回填的 user_id（首登 /v1/me phone 匹配）
  scope           JSON         NOT NULL,                    -- 复用 MachineScope{agents,workspaces}（软引导目录）
  status          VARCHAR(32)  NOT NULL DEFAULT 'pending',  -- pending/active/revoked/expired/suspended
  expires_at      DATETIME(6)  NULL,                        -- 可选到期；NULL=长期（仍可手撤）
  created_at      DATETIME(6)  NOT NULL DEFAULT NOW(6),
  accepted_at     DATETIME(6)  NULL,                        -- grantee 承接时刻
  revoked         TINYINT(1)   NOT NULL DEFAULT 0,
  KEY idx_share_grantee_acct  (grantee_account, revoked),
  KEY idx_share_grantee_phone (grantee_phone, revoked),
  KEY idx_share_machine       (machine_id, revoked),
  KEY idx_share_sharer        (sharer_account, revoked)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
