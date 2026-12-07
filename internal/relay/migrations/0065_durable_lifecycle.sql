-- v0.8.3 M1：持久生命周期动作、证据义务、工件引用与鹿灯 outbox。
--
-- 只新增表，不改既有对象。WorkOrder 的新状态（evidence_pending / evidence_ready / qc_running /
-- qc_passed / qc_rejected）落在既有 state 列上，是纯 additive 的取值扩展——存量行一个字节不动。
--
-- 有界纪律：这四张表都只保存**结构化元数据与引用**。截图、录屏、构建包、终端字节、prompt 与鹿灯
-- 文档正文都不进这里，只以 sha256 + storage_ref 的形式被指向。

CREATE TABLE IF NOT EXISTS lifecycle_actions (
  id                       VARCHAR(64)  NOT NULL,
  owner                    VARCHAR(191) NOT NULL,
  project_id               VARCHAR(64)  NULL,
  work_order_id            VARCHAR(64)  NULL,
  -- Robin 的 PipelineRun 与阶段标识。Kite 不解释其语义，只原样带回，让回执能挂回发起方的阶段。
  run_id                   VARCHAR(191) NOT NULL DEFAULT '',
  stage_id                 VARCHAR(191) NOT NULL DEFAULT '',
  kind                     VARCHAR(64)  NOT NULL,
  target_app               VARCHAR(64)  NOT NULL DEFAULT '',
  target_tool              VARCHAR(128) NOT NULL DEFAULT '',
  -- 动作类型特有的有界结构化参数（如 shell 的命令与工作目录）。不是自由载荷，且绝不放凭据。
  params_json              JSON NOT NULL,
  depends_on_json          JSON NOT NULL,
  condition_json           JSON NOT NULL,
  input_json               JSON NOT NULL,
  output_json              JSON NOT NULL,
  idempotency_key          VARCHAR(191) NOT NULL,
  authorization_json       JSON NOT NULL,
  -- 授权期限单列一列而不是只埋在 JSON 里：过期动作要能被一条索引扫出来，
  -- 而不是全表反序列化之后才发现它早该 expired。
  authorization_expires_at DATETIME(6) NULL,
  max_attempts             INT UNSIGNED NOT NULL,
  attempt                  INT UNSIGNED NOT NULL DEFAULT 0,
  backoff_seconds          INT UNSIGNED NOT NULL DEFAULT 5,
  state                    VARCHAR(32)  NOT NULL,
  lease_owner              VARCHAR(191) NOT NULL DEFAULT '',
  lease_until              DATETIME(6) NULL,
  available_at             DATETIME(6) NOT NULL,
  last_error               VARCHAR(512) NOT NULL DEFAULT '',
  receipt_json             JSON NOT NULL,
  revision                 BIGINT UNSIGNED NOT NULL DEFAULT 1,
  created_at               DATETIME(6) NOT NULL,
  updated_at               DATETIME(6) NOT NULL,
  PRIMARY KEY (id),
  -- 至少一次投递的另一半：同一 owner 下一个幂等键只可能有一条动作。
  UNIQUE KEY uq_lifecycle_idempotency (owner, idempotency_key),
  KEY idx_lifecycle_queue (owner, state, available_at),
  -- 重启恢复扫这条：过期租约与 owner 无关，按 (state, lease_until) 一次扫完。
  KEY idx_lifecycle_lease (state, lease_until),
  KEY idx_lifecycle_expiry (state, authorization_expires_at),
  KEY idx_lifecycle_project (owner, project_id, created_at),
  KEY idx_lifecycle_work_order (owner, work_order_id, created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS artifact_refs (
  id               VARCHAR(64)  NOT NULL,
  owner            VARCHAR(191) NOT NULL,
  -- 这两列用空串而不是 NULL：下面的去重唯一键含 work_order_id，而 **MySQL 的 UNIQUE 索引允许
  -- 多个 NULL**——一份不挂在任何工单上的工件（如委托 shell 的输出）若存 NULL，同内容交两次会
  -- 各插一条，去重直接失效，且与内存实现（拼空串参与去重）语义不一致。
  project_id       VARCHAR(64)  NOT NULL DEFAULT '',
  work_order_id    VARCHAR(64)  NOT NULL DEFAULT '',
  attempt          INT UNSIGNED NOT NULL DEFAULT 0,
  kind             VARCHAR(64)  NOT NULL,
  sha256           CHAR(64)     NOT NULL,
  size_bytes       BIGINT UNSIGNED NOT NULL,
  mime             VARCHAR(128) NOT NULL,
  producer         VARCHAR(191) NOT NULL,
  run_id           VARCHAR(191) NOT NULL DEFAULT '',
  workspace_digest CHAR(64)     NOT NULL DEFAULT '',
  build_digest     VARCHAR(191) NOT NULL DEFAULT '',
  storage_ref      VARCHAR(1024) NOT NULL,
  created_at       DATETIME(6)  NOT NULL,
  PRIMARY KEY (id),
  -- 同一份东西交两次不该变成两份证据。
  UNIQUE KEY uq_artifact_content (owner, work_order_id, attempt, sha256),
  KEY idx_artifact_work_order (owner, work_order_id, attempt, created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS evidence_obligations (
  id                  VARCHAR(64)  NOT NULL,
  owner               VARCHAR(191) NOT NULL,
  project_id          VARCHAR(64)  NOT NULL,
  work_order_id       VARCHAR(64)  NOT NULL,
  attempt             INT UNSIGNED NOT NULL DEFAULT 0,
  requirement         VARCHAR(128) NOT NULL,
  material_kind       VARCHAR(64)  NOT NULL,
  is_required         TINYINT(1)   NOT NULL DEFAULT 1,
  collector           VARCHAR(32)  NOT NULL,
  workspace_digest    CHAR(64)     NOT NULL DEFAULT '',
  build_digest        VARCHAR(191) NOT NULL DEFAULT '',
  artifact_id         VARCHAR(64)  NULL,
  state               VARCHAR(32)  NOT NULL,
  verify_receipt_json JSON NOT NULL,
  revision            BIGINT UNSIGNED NOT NULL DEFAULT 1,
  created_at          DATETIME(6)  NOT NULL,
  updated_at          DATETIME(6)  NOT NULL,
  PRIMARY KEY (id),
  -- 一次尝试的一条要求只存在一份义务；重试换 attempt，不换考卷内容。
  UNIQUE KEY uq_evidence_requirement (work_order_id, attempt, requirement),
  KEY idx_evidence_work_order (owner, work_order_id, attempt),
  KEY idx_evidence_state (owner, state, updated_at),
  CONSTRAINT fk_evidence_project FOREIGN KEY (project_id)
    REFERENCES action_projects(id) ON DELETE CASCADE,
  CONSTRAINT fk_evidence_work_order FOREIGN KEY (work_order_id)
    REFERENCES work_orders(id) ON DELETE CASCADE,
  -- 工件被清理时只断开引用，不连坐删除义务：义务还在，只是又变回"缺证据"。
  CONSTRAINT fk_evidence_artifact FOREIGN KEY (artifact_id)
    REFERENCES artifact_refs(id) ON DELETE SET NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS deerlight_sync_obligations (
  seq              BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  id               VARCHAR(64)  NOT NULL,
  owner            VARCHAR(191) NOT NULL,
  project_id       VARCHAR(64)  NULL,
  work_order_id    VARCHAR(64)  NULL,
  event_id         VARCHAR(64)  NOT NULL,
  event_type       VARCHAR(64)  NOT NULL,
  document_id      VARCHAR(191) NOT NULL,
  -- 0 = 目标文档尚不存在，本次是首次创建；非 0 = CAS 基准版本。
  expected_version BIGINT UNSIGNED NOT NULL DEFAULT 0,
  payload_json     JSON NOT NULL,
  state            VARCHAR(32)  NOT NULL,
  attempt          INT UNSIGNED NOT NULL DEFAULT 0,
  available_at     DATETIME(6)  NOT NULL,
  receipt_version  BIGINT UNSIGNED NULL,
  last_error       VARCHAR(512) NOT NULL DEFAULT '',
  revision         BIGINT UNSIGNED NOT NULL DEFAULT 1,
  created_at       DATETIME(6)  NOT NULL,
  updated_at       DATETIME(6)  NOT NULL,
  PRIMARY KEY (seq),
  UNIQUE KEY uq_ssot_sync_id (id),
  -- 同一件正式事实不会因为重复投递而在鹿灯里长出第二个版本。
  UNIQUE KEY uq_ssot_sync_event (owner, event_id),
  -- 写回按 seq 顺序取：鹿灯上不该出现"结论先于依据"。
  KEY idx_ssot_sync_queue (state, available_at, seq),
  KEY idx_ssot_sync_owner (owner, project_id, seq)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
