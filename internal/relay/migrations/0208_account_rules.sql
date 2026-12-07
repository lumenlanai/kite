-- 账号守则（v0.26 R-STORE）：账号级协作习惯，每条一句话、带场景与出处。
-- 与 memories 不共表：守则是用户背书、要带进任务单的东西，结论层的开关与校验不适用。
-- Additive：旧 relay 不认这四张表。MySQL 8.0.13 不执行 CHECK，枚举与长度校验在仓储入口（account_rules.go）。
CREATE TABLE IF NOT EXISTS account_rule_meta (
  owner      VARCHAR(191) NOT NULL PRIMARY KEY,
  revision   BIGINT UNSIGNED NOT NULL DEFAULT 0,
  next_seq   INT UNSIGNED NOT NULL DEFAULT 1,
  updated_at DATETIME(6) NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS account_rules (
  id             VARCHAR(64)  NOT NULL PRIMARY KEY,
  owner          VARCHAR(191) NOT NULL,
  seq            INT UNSIGNED NOT NULL,
  one_line       VARCHAR(255) NOT NULL,
  detail         TEXT         NOT NULL,
  scenes_json    JSON         NOT NULL,
  sources_json   JSON         NOT NULL,
  state          VARCHAR(16)  NOT NULL,
  gate_json      JSON         NULL,
  merged_into    VARCHAR(64)  NOT NULL DEFAULT '',
  retired_reason VARCHAR(500) NOT NULL DEFAULT '',
  derived_from_json JSON      NULL,
  version        BIGINT UNSIGNED NOT NULL DEFAULT 1,
  writer_kind    VARCHAR(16)  NOT NULL,
  writer_id      VARCHAR(191) NOT NULL,
  created_at     DATETIME(6)  NOT NULL,
  updated_at     DATETIME(6)  NOT NULL,
  UNIQUE KEY uq_rules_owner_seq (owner, seq),
  KEY idx_rules_owner_state (owner, state)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS account_rule_events (
  id            BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY,
  owner         VARCHAR(191) NOT NULL,
  rule_id       VARCHAR(64)  NOT NULL,
  rule_version  BIGINT UNSIGNED NOT NULL,
  kind          VARCHAR(24)  NOT NULL,
  action_id     VARCHAR(64)  NOT NULL DEFAULT '',
  lane_key      VARCHAR(64)  NOT NULL DEFAULT '',
  session_id    VARCHAR(191) NOT NULL DEFAULT '',
  brief_path    VARCHAR(255) NOT NULL DEFAULT '',
  brief_version INT UNSIGNED NOT NULL DEFAULT 0,
  detail_json   JSON         NULL,
  dedupe        VARCHAR(191) NULL,
  created_at    DATETIME(6)  NOT NULL,
  UNIQUE KEY uq_rule_events_dedupe (dedupe),
  KEY idx_rule_events_rule (owner, rule_id, created_at),
  KEY idx_rule_events_action (owner, action_id, kind),
  KEY idx_rule_events_kind (owner, kind)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

-- 写类工具的幂等日志：同键同参重放回原结果，同键异参拒绝。只留 7 天，每次写入顺手清掉该账号过期的行（account_rules_mysql.go）。
CREATE TABLE IF NOT EXISTS account_rule_idem (
  owner       VARCHAR(191) NOT NULL,
  idem_key    VARCHAR(191) NOT NULL,
  op          VARCHAR(32)  NOT NULL,
  args_sha    CHAR(64)     NOT NULL,
  result_json JSON         NOT NULL,
  created_at  DATETIME(6)  NOT NULL,
  PRIMARY KEY (owner, idem_key),
  KEY idx_rule_idem_created (owner, created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
