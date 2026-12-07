-- v0.10.22：每一次真实执行尝试从开始到终态都有持久回执。
CREATE TABLE IF NOT EXISTS action_attempt_receipts (
  owner           VARCHAR(191) NOT NULL,
  project_id      VARCHAR(64)  NOT NULL,
  work_order_id   VARCHAR(64)  NOT NULL,
  attempt         INT UNSIGNED NOT NULL,
  kind            VARCHAR(16)  NOT NULL,
  actual_machine  VARCHAR(256) NOT NULL,
  actual_agent    VARCHAR(128) NOT NULL,
  execution_id    VARCHAR(191) NOT NULL,
  started_at      DATETIME(6)  NOT NULL,
  deadline        DATETIME(6)  NOT NULL,
  finished_at     DATETIME(6)  NULL,
  result          VARCHAR(16)  NOT NULL,
  failure_code    VARCHAR(64)  NOT NULL DEFAULT '',
  body_received   BOOLEAN      NOT NULL DEFAULT FALSE,
  report_received BOOLEAN      NOT NULL DEFAULT FALSE,
  created_at      DATETIME(6)  NOT NULL,
  updated_at      DATETIME(6)  NOT NULL,
  PRIMARY KEY (owner, work_order_id, attempt),
  KEY idx_attempt_receipt_project (owner, project_id, started_at),
  CONSTRAINT fk_attempt_receipt_project
    FOREIGN KEY (project_id) REFERENCES action_projects(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
