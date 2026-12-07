-- v0.9.1 plan 07：领队调用记录（拍板事项 5）。
--
-- 拍板：领队调用上界可配、默认不限，不主动打断。正因为默认不限，**可见性就是唯一的护栏**——
-- 行动里要能看到累计调用了几次、每次花在哪个节点上，而不是只给一个总数。
--
-- 幂等键是「同一批次只问一次」的锚：重放、崩溃恢复、两个协程同时推进同一场行动，
-- 都不该变成第二次调用——那是真金白银。

CREATE TABLE IF NOT EXISTS action_lead_invocations (
  owner           VARCHAR(191) NOT NULL,
  project_id      VARCHAR(64)  NOT NULL,
  -- 一场行动内单调递增，就是「第几次调用」。
  seq             BIGINT UNSIGNED NOT NULL,
  purpose         VARCHAR(32)  NOT NULL,
  -- 这一次花在哪些节点上。产出首版计划时为空（那时还没有节点）。
  node_ids_json   JSON NOT NULL,
  plan_revision   BIGINT UNSIGNED NOT NULL DEFAULT 0,
  -- 这一次实际起了几趟进程：形状不对会重试，用户有权看到这笔成本。
  attempts        INT UNSIGNED NOT NULL DEFAULT 0,
  duration_ms     BIGINT NOT NULL DEFAULT 0,
  outcome         VARCHAR(16)  NOT NULL,
  error_text      TEXT NULL,
  idempotency_key VARCHAR(191) NOT NULL,
  created_at      DATETIME(6)  NOT NULL,
  PRIMARY KEY (owner, project_id, seq),
  UNIQUE KEY uq_lead_invocation_idem (owner, project_id, idempotency_key),
  CONSTRAINT fk_lead_invocation_project
    FOREIGN KEY (project_id) REFERENCES action_projects(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
