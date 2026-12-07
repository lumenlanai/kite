-- 0020 个人通知（站内信 fan-out-on-write，plan 03 WS1）。
-- 角色：每个用户的通知各落一行（个人 fan-out），承载会员提醒 / 机器分享 / 安全 / 系统四类。
--   未读计数 = COUNT(read_at IS NULL)；DB 是未读数唯一权威（WS 仅加速、重连纠偏，plan 03 §3.3 红线）。
--
-- dedupe 去重（[plan 03 §3.6] 站内 / 邮件共用 dedupe_key、同 key 站内只一条）：
--   · dedupe_key 用 **NULL** 表示「本条不去重」（MySQL UNIQUE 允许多个 NULL；但不允许多个 ''，故不能用 '' 占位）；
--   · 去重型恒写非空 key → UNIQUE(account_id, dedupe_key) 保证同账号同 key 只一行；
--   · 写入用 INSERT ... ON DUPLICATE KEY UPDATE id=id：RowsAffected==1 → 新插；==0 → 已存在（dedupe 命中、不重插）。
--
-- urgent 派生标记（[plan 03 §3.1] 安全 / 账单失败类未读 → 红点 --vermilion，否则中性 --azure）：
--   应用层在 Emit 时落值（security 类 + charge_failed/past_due 类型恒 1），未读紧急计数 = COUNT(read_at IS NULL AND urgent=1)，
--   红点判定 SQL 化、与具体 type 解耦、不漏判。
--
-- GTID-safe（阿里云 RDS 强一致，见 0008 Error 3775 教训，0015/0016/0017 实证）：
--   · 全部常量 DEFAULT（禁表达式 DEFAULT）；created_at 用 NOW(6) 函数默认（RDS 允许）；
--   · read_at / dedupe_key 列 NULL，应用层写值（禁表达式 DEFAULT）；payload/body 同理 NULL；
--   · CREATE TABLE IF NOT EXISTS 幂等 + utf8mb4。
-- 改本表加列须同步 notify_repo_mysql.go 的 INSERT/VALUES/args 与 SELECT/Scan（0015 教训）。

CREATE TABLE IF NOT EXISTS notifications (
  id            VARCHAR(191) PRIMARY KEY,
  account_id    VARCHAR(191) NOT NULL,
  type          VARCHAR(64)  NOT NULL DEFAULT '',       -- 业务类型（share.granted / billing.expired / security.cross_tenant …）
  category      VARCHAR(32)  NOT NULL DEFAULT 'system',  -- system|share|billing|security（对齐 4 tab）
  title         VARCHAR(255) NOT NULL DEFAULT '',
  body          TEXT         NULL,                        -- 正文（markdown，应用层写值）
  payload       JSON         NULL,                        -- 结构化载荷（如 share 的 machineId；应用层写值，禁表达式 DEFAULT）
  action_state  VARCHAR(16)  NOT NULL DEFAULT '',        -- ''|pending|accepted|dismissed（操作型 CTA 处理态）
  urgent        TINYINT(1)   NOT NULL DEFAULT 0,         -- 紧急（安全 / 账单失败类）→ 红点
  dedupe_key    VARCHAR(191) NULL,                        -- 站内 / 邮件共用去重键（NULL=不去重；非空=同账号同 key 唯一）
  read_at       DATETIME(6)  NULL,                        -- 已读时刻（NULL=未读，跨设备持久）
  created_at    DATETIME(6)  NOT NULL DEFAULT NOW(6),
  UNIQUE KEY uniq_acct_dedupe (account_id, dedupe_key),
  KEY idx_acct_read (account_id, read_at),
  KEY idx_acct_cat_time (account_id, category, created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
