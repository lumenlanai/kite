-- 行动概览改版 W1：达成条件、待办单条版本与关联、待办回复、写入幂等键（设计 KITE-DOSSIER-USER-TODOS §4.1）。
--
-- agent_task_criteria：达成条件。state 只由本行动当前主持写；title / detail / sort_order 是「条件本身」，只经用户确认或用户本人改。
--   version 是单条 CAS；deleted_at 软删除（条目留作审计，不再出现在概览里）。
-- agent_task_overview_meta：每条行动一行，criteria_rev 在条件被增、删、改（名称 / 口径 / 排序）时 +1，状态与进度的更新不动它；
--   申请修改的待决项记下当时的 criteria_rev，同意时若已变就转为过期，不应用。
-- agent_task_todo_replies：用户对待办的回复，delivery 记是否已送到主持。
-- agent_task_write_keys：写入幂等键（保留 24 小时由清扫删除）：同键同参回原结果，同键异参拒绝。
-- agent_task_todos 加列（一条 ALTER，半途退出后由迁移器逐列补齐）：kind 种类、links_json 关联入口、version 单条版本、done_at / done_by 谁何时标的完成。
CREATE TABLE IF NOT EXISTS agent_task_criteria (
  owner            VARCHAR(191) NOT NULL,
  task_id          VARCHAR(64)  NOT NULL,
  id               VARCHAR(32)  NOT NULL,
  title            VARCHAR(480) NOT NULL,
  detail           TEXT         NULL,
  sort_order       INT          NOT NULL DEFAULT 0,
  state            VARCHAR(8)   NOT NULL DEFAULT 'pending',
  progress         TINYINT UNSIGNED NULL,
  note             VARCHAR(480) NULL,
  evidence_json    TEXT         NULL,
  version          INT UNSIGNED NOT NULL DEFAULT 1,
  updated_by_kind  VARCHAR(16)  NOT NULL DEFAULT '',
  updated_by_id    VARCHAR(80)  NOT NULL DEFAULT '',
  created_at       DATETIME(3)  NOT NULL,
  updated_at       DATETIME(3)  NOT NULL,
  deleted_at       DATETIME(3)  NULL,
  PRIMARY KEY (owner, task_id, id),
  KEY idx_agent_task_criteria_task (task_id, deleted_at, sort_order)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS agent_task_overview_meta (
  task_id      VARCHAR(64)  NOT NULL,
  owner        VARCHAR(191) NOT NULL,
  criteria_rev BIGINT UNSIGNED NOT NULL DEFAULT 0,
  PRIMARY KEY (task_id),
  KEY idx_agent_task_overview_meta_owner (owner)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS agent_task_todo_replies (
  owner      VARCHAR(191) NOT NULL,
  task_id    VARCHAR(64)  NOT NULL,
  todo_id    BIGINT       NOT NULL,
  id         BIGINT       NOT NULL AUTO_INCREMENT,
  text       VARCHAR(8000) NOT NULL,
  by_kind    VARCHAR(16)  NOT NULL,
  by_id      VARCHAR(80)  NOT NULL DEFAULT '',
  delivery   VARCHAR(12)  NOT NULL DEFAULT 'queued',
  notice_id  VARCHAR(80)  NOT NULL DEFAULT '',
  created_at DATETIME(3)  NOT NULL,
  PRIMARY KEY (id),
  KEY idx_agent_task_todo_replies_todo (task_id, todo_id, id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS agent_task_write_keys (
  owner       VARCHAR(191) NOT NULL,
  task_id     VARCHAR(64)  NOT NULL,
  idem_key    VARCHAR(80)  NOT NULL,
  op          VARCHAR(40)  NOT NULL,
  args_sha256 CHAR(64)     NOT NULL,
  result_json MEDIUMTEXT   NULL,
  created_at  DATETIME(3)  NOT NULL,
  PRIMARY KEY (owner, task_id, idem_key),
  KEY idx_agent_task_write_keys_created (created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

ALTER TABLE agent_task_todos
  ADD COLUMN kind VARCHAR(8) NOT NULL DEFAULT 'do',
  ADD COLUMN links_json TEXT NULL,
  ADD COLUMN version INT UNSIGNED NOT NULL DEFAULT 1,
  ADD COLUMN done_at DATETIME(3) NULL,
  ADD COLUMN done_by VARCHAR(80) NOT NULL DEFAULT '';
