-- v0.7.0 M4：会话绑定的结构化 WorkReport 与持久 DecisionInbox。
--
-- 报告按 work_order + attempt + revision 追加，保留每次修订的幂等证据；inbox 以自增 seq
-- 提供稳定恢复游标。两表只保存有界结构化元数据，不保存 prompt、终端字节或凭据。

CREATE TABLE IF NOT EXISTS action_work_reports (
  owner                  VARCHAR(191) NOT NULL,
  project_id             VARCHAR(64)  NOT NULL,
  work_order_id          VARCHAR(64)  NOT NULL,
  attempt                INT UNSIGNED NOT NULL,
  session_id             VARCHAR(64)  NOT NULL,
  schema_name            VARCHAR(128) NOT NULL,
  completion_state       VARCHAR(32)  NOT NULL,
  summary                TEXT NOT NULL,
  changes_json           JSON NOT NULL,
  evidence_refs_json     JSON NOT NULL,
  decision_requests_json JSON NOT NULL,
  follow_ups_json        JSON NOT NULL,
  idempotency_key        VARCHAR(191) NOT NULL,
  revision               BIGINT UNSIGNED NOT NULL,
  created_at             DATETIME(6) NOT NULL,
  updated_at             DATETIME(6) NOT NULL,
  PRIMARY KEY (work_order_id, attempt, revision),
  UNIQUE KEY uq_action_report_idempotency
    (owner, work_order_id, attempt, idempotency_key),
  KEY idx_action_report_project (owner, project_id, created_at),
  CONSTRAINT fk_action_report_project FOREIGN KEY (project_id)
    REFERENCES action_projects(id) ON DELETE CASCADE,
  CONSTRAINT fk_action_report_work_order FOREIGN KEY (work_order_id)
    REFERENCES work_orders(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS action_decision_inbox (
  seq                   BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  id                    VARCHAR(64)  NOT NULL,
  owner                 VARCHAR(191) NOT NULL,
  project_id            VARCHAR(64)  NOT NULL,
  work_order_id         VARCHAR(64)  NULL,
  attempt               INT UNSIGNED NOT NULL DEFAULT 0,
  event_type            VARCHAR(64)  NOT NULL,
  payload_json          JSON NOT NULL,
  idempotency_key       VARCHAR(191) NOT NULL,
  acked_at              DATETIME(6) NULL,
  acked_by_session_id   VARCHAR(64) NOT NULL DEFAULT '',
  created_at            DATETIME(6) NOT NULL,
  PRIMARY KEY (seq),
  UNIQUE KEY uq_action_inbox_id (id),
  UNIQUE KEY uq_action_inbox_idempotency (owner, project_id, idempotency_key),
  KEY idx_action_inbox_project (owner, project_id, seq),
  KEY idx_action_inbox_unacked (owner, project_id, acked_at, seq),
  CONSTRAINT fk_action_inbox_project FOREIGN KEY (project_id)
    REFERENCES action_projects(id) ON DELETE CASCADE,
  CONSTRAINT fk_action_inbox_work_order FOREIGN KEY (work_order_id)
    REFERENCES work_orders(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
