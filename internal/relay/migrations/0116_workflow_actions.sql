-- v0.13.0：受控工作流行动（行动模板 + 行动 + 计划修订 + 时间线）。
--
-- 只新增表，不动旧行动（action_projects / work_orders）。行动整体是一份文档，按 version 做 CAS；
-- 文档里只有计划、任务、报告摘要与码，不存凭据、不存提示词原文、不存终端内容。

CREATE TABLE IF NOT EXISTS action_templates (
  owner        VARCHAR(191) NOT NULL,
  template_id  VARCHAR(64)  NOT NULL,
  doc          JSON NOT NULL,
  revision     BIGINT UNSIGNED NOT NULL,
  updated_at   DATETIME(6) NOT NULL,
  PRIMARY KEY (owner, template_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS workflow_runs (
  run_id      VARCHAR(64)  NOT NULL,
  owner       VARCHAR(191) NOT NULL,
  status      VARCHAR(32)  NOT NULL,
  doc         JSON NOT NULL,
  version     BIGINT UNSIGNED NOT NULL,
  created_at  DATETIME(6) NOT NULL,
  updated_at  DATETIME(6) NOT NULL,
  PRIMARY KEY (run_id),
  KEY idx_workflow_runs_owner (owner, updated_at),
  KEY idx_workflow_runs_status (status)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS workflow_events (
  run_id  VARCHAR(64)  NOT NULL,
  seq     BIGINT UNSIGNED NOT NULL,
  owner   VARCHAR(191) NOT NULL,
  at      DATETIME(6) NOT NULL,
  kind    VARCHAR(64)  NOT NULL,
  data    JSON NOT NULL,
  PRIMARY KEY (run_id, seq)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS workflow_plans (
  run_id      VARCHAR(64)  NOT NULL,
  revision    INT UNSIGNED NOT NULL,
  owner       VARCHAR(191) NOT NULL,
  doc         JSON NOT NULL,
  created_at  DATETIME(6) NOT NULL,
  PRIMARY KEY (run_id, revision)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
