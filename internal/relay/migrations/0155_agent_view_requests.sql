-- 调试页「请你看一眼」并入「等你决定」第二步：待看记录独立表（设计 KITE-SHOW-INBOX §2.2）。
--
-- 为什么独立表而不是给 agent_decisions 加 kind 列：回滚到 v0.18.x 镜像时，旧镜像里读写 agent_decisions 的
-- 十五处调用点都没有 kind 条件，会把 view 行当成「智能体的提问」；独立表在旧镜像里没有任何读点，回滚 = 退镜像。
-- 本文件只建表，不动任何既有表。迁移器按 ';' 逐句执行、只剥整行注释，所以列说明都写在这里而不是行尾。
--
-- 列说明：
--   id：vw_<uuid>，只在待看记录里使用；dc_ / av_ 仍是提问表的 ID。
--   path：wire.SafeDebugPath 的输出，空 = 站点根。
--   session_id / asker_credential：最初的发问方（合并不改写）；会话内发问时 credential 为空。
--   participants：[{sessionId, credential, firstAt, withdrawnAt}]，只在持有行锁时读写。
--   status：pending / answered（= opened）/ expired / withdrawn。
--   revision：内容每合并一次 +1（展示回执不动它）。
--   resolved_by：user / asker / relay；resolved_via：web / delegate / mcp / deadline。
--   surfaced_at：首次真正出现在用户屏幕上（展示遥测，不是看过 / 打开的证据）。
--   open_attempt / open_attempt_until / open_revision：本次打开尝试的令牌、30 秒租约、占位时冻结的内容版本。
--   opened_idem / opened_tunnel：完成打开动作的幂等键、落定时签票的隧道 ID（内存态，重启后可能失效）。
--   pending_key：只在 pending 时有值的业务键（普通请求 = 机器 + 端口；委托请求再加任务与路径），
--     唯一索引 (owner, pending_key) 允许多个 NULL，所以终态行自动释放业务键。
CREATE TABLE IF NOT EXISTS agent_view_requests (
  id                 VARCHAR(64)  NOT NULL,
  owner              VARCHAR(191) NOT NULL,
  machine_id         VARCHAR(160) NOT NULL,
  port               SMALLINT UNSIGNED NOT NULL,
  path               VARCHAR(512) NOT NULL DEFAULT '',
  title              VARCHAR(255) NOT NULL DEFAULT '',
  note               VARCHAR(255) NOT NULL DEFAULT '',
  agent              VARCHAR(64)  NOT NULL DEFAULT '',
  session_id         VARCHAR(160) NOT NULL DEFAULT '',
  asker_credential   VARCHAR(160) NOT NULL DEFAULT '',
  delegate_task_id   VARCHAR(64)  NOT NULL DEFAULT '',
  delegate_app_id    VARCHAR(64)  NOT NULL DEFAULT '',
  participants       JSON         NOT NULL,
  status             VARCHAR(16)  NOT NULL,
  revision           INT UNSIGNED NOT NULL DEFAULT 1,
  resolved_by        VARCHAR(32)  NOT NULL DEFAULT '',
  resolved_via       VARCHAR(32)  NOT NULL DEFAULT '',
  created_at         DATETIME(6)  NOT NULL,
  expires_at         DATETIME(6)  NOT NULL,
  resolved_at        DATETIME(6)  NULL,
  surfaced_at        DATETIME(6)  NULL,
  open_attempt       CHAR(32)     NULL,
  open_attempt_until DATETIME(6)  NULL,
  open_revision      INT UNSIGNED NULL,
  opened_idem        VARCHAR(64)  NULL,
  opened_tunnel      VARCHAR(64)  NULL,
  pending_key        CHAR(64) GENERATED ALWAYS AS (
    CASE WHEN status = 'pending' THEN SHA2(CONCAT_WS(0x1F, machine_id, port,
      IF(delegate_task_id = '', '', CONCAT('t', 0x1F, delegate_task_id, 0x1F, path))), 256) END) VIRTUAL,
  PRIMARY KEY (id),
  UNIQUE KEY uq_agent_view_requests_pending (owner, pending_key),
  KEY idx_agent_view_requests_owner (owner, status, created_at),
  KEY idx_agent_view_requests_due (status, expires_at),
  KEY idx_agent_view_requests_session (owner, session_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
