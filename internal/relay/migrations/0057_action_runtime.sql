-- v0.7.0 M2：行动中心持久任务图与 relay 单写资源租约。
--
-- 只新增表，不改 DelegatedTask / Session 等既有对象。上下文、领队快照和验收规格只保存结构化
-- 元数据与 Deerlight 引用，不复制文档正文、prompt 或终端内容。

CREATE TABLE IF NOT EXISTS action_projects (
  id                         VARCHAR(64)  NOT NULL,
  owner                      VARCHAR(191) NOT NULL,
  title                      VARCHAR(256) NOT NULL,
  objective                  TEXT NOT NULL,
  context_refs_json          JSON NOT NULL,
  contract_ref_json          JSON NOT NULL,
  orchestrator_snapshot_json JSON NOT NULL,
  limits_snapshot_json       JSON NOT NULL,
  state                      VARCHAR(32) NOT NULL,
  revision                   BIGINT UNSIGNED NOT NULL DEFAULT 1,
  last_dispatched_at         DATETIME(6) NULL,
  created_at                 DATETIME(6) NOT NULL,
  updated_at                 DATETIME(6) NOT NULL,
  PRIMARY KEY (id),
  KEY idx_action_project_owner (owner, updated_at),
  KEY idx_action_project_queue (owner, last_dispatched_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS work_orders (
  id                       VARCHAR(64)  NOT NULL,
  owner                    VARCHAR(191) NOT NULL,
  project_id               VARCHAR(64)  NOT NULL,
  parent_id                VARCHAR(64)  NULL,
  dependency_ids_json      JSON NOT NULL,
  delegated_task_id        VARCHAR(64)  NULL,
  objective                TEXT NOT NULL,
  scope_json               JSON NOT NULL,
  acceptance_criteria_json JSON NOT NULL,
  target_machine           VARCHAR(256) NOT NULL,
  target_agent             VARCHAR(128) NOT NULL,
  workspace                VARCHAR(4096) NOT NULL,
  mode                     VARCHAR(16)  NOT NULL,
  session_id               VARCHAR(64)  NOT NULL DEFAULT '',
  attempt                  INT UNSIGNED NOT NULL DEFAULT 0,
  state                    VARCHAR(32)  NOT NULL,
  result_schema            VARCHAR(128) NOT NULL,
  idempotency_key          VARCHAR(191) NOT NULL,
  revision                 BIGINT UNSIGNED NOT NULL DEFAULT 1,
  created_at               DATETIME(6) NOT NULL,
  updated_at               DATETIME(6) NOT NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uq_work_order_idempotency (owner, project_id, idempotency_key),
  UNIQUE KEY uq_work_order_delegated_task (delegated_task_id),
  KEY idx_work_order_project (owner, project_id, created_at),
  KEY idx_work_order_queue (owner, state, created_at),
  CONSTRAINT fk_work_order_project FOREIGN KEY (project_id)
    REFERENCES action_projects(id) ON DELETE CASCADE,
  CONSTRAINT fk_work_order_parent FOREIGN KEY (parent_id)
    REFERENCES work_orders(id) ON DELETE SET NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

-- 每个 owner + resource_key 留一条稳定仲裁行。事务先按排序后的 key 锁这些行，再检查 active
-- demand，避免两个“当前都没人占”的并发事务同时插入第一条 claim。
CREATE TABLE IF NOT EXISTS action_resource_locks (
  owner        VARCHAR(191) NOT NULL,
  resource_key VARCHAR(512) NOT NULL,
  created_at   DATETIME(6) NOT NULL,
  PRIMARY KEY (owner, resource_key)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS resource_claims (
  id            VARCHAR(64)  NOT NULL,
  owner         VARCHAR(191) NOT NULL,
  project_id    VARCHAR(64)  NOT NULL,
  work_order_id VARCHAR(64)  NOT NULL,
  attempt       INT UNSIGNED NOT NULL,
  lease_owner   VARCHAR(191) NOT NULL,
  lease_until   DATETIME(6) NOT NULL,
  created_at    DATETIME(6) NOT NULL,
  updated_at    DATETIME(6) NOT NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uq_resource_claim_attempt (work_order_id, attempt),
  KEY idx_resource_claim_owner_lease (owner, lease_until),
  CONSTRAINT fk_resource_claim_project FOREIGN KEY (project_id)
    REFERENCES action_projects(id) ON DELETE CASCADE,
  CONSTRAINT fk_resource_claim_work_order FOREIGN KEY (work_order_id)
    REFERENCES work_orders(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS resource_claim_demands (
  claim_id     VARCHAR(64)  NOT NULL,
  resource_key VARCHAR(512) NOT NULL,
  mode         VARCHAR(16)  NOT NULL,
  units        INT UNSIGNED NOT NULL,
  capacity     INT UNSIGNED NOT NULL,
  PRIMARY KEY (claim_id, resource_key),
  KEY idx_resource_demand_key (resource_key),
  CONSTRAINT fk_resource_demand_claim FOREIGN KEY (claim_id)
    REFERENCES resource_claims(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
