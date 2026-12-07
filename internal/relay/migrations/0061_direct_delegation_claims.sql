-- v0.7.6：控制台 direct 委派与行动项目 WorkOrder 共用 action_resource_locks 仲裁行。
--
-- 这张 provisional claim 表在直接委派写入 DelegatedTask 前、或 managed 领队创建进程前取得。
-- delegated_task_id 是沿首个 direct 用例保留的列名，值实际是 owner 内不透明 admission subject
-- （direct 用 DelegatedTask id，领队用 lead-<ActionProject id>），故不设外键。失败/终态主动释放，
-- lease_until 是崩溃兜底。两类 claim 的 demand 分表保存，acquire 路径在锁住相同
-- owner+resource_key 后同时读取两表，形成跨入口原子互斥。

CREATE TABLE IF NOT EXISTS direct_resource_claims (
  id                VARCHAR(64)  NOT NULL,
  owner             VARCHAR(191) NOT NULL,
  delegated_task_id VARCHAR(64)  NOT NULL,
  attempt           INT UNSIGNED NOT NULL DEFAULT 1,
  lease_owner       VARCHAR(191) NOT NULL,
  lease_until       DATETIME(6) NOT NULL,
  created_at        DATETIME(6) NOT NULL,
  updated_at        DATETIME(6) NOT NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uq_direct_claim_owner_task (owner, delegated_task_id),
  KEY idx_direct_claim_owner_lease (owner, lease_until)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS direct_resource_claim_demands (
  claim_id          VARCHAR(64)  NOT NULL,
  resource_key      VARCHAR(512) NOT NULL,
  mode              VARCHAR(16)  NOT NULL,
  units             INT UNSIGNED NOT NULL,
  capacity          INT UNSIGNED NOT NULL,
  cooldown_seconds  INT UNSIGNED NOT NULL DEFAULT 0,
  PRIMARY KEY (claim_id, resource_key),
  KEY idx_direct_demand_key (resource_key),
  CONSTRAINT fk_direct_demand_claim FOREIGN KEY (claim_id)
    REFERENCES direct_resource_claims(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
