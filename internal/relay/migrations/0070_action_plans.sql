-- v0.9.1 plan 06：计划是一等对象（P2）。
--
-- 纯新增：两张表 + work_orders 上一个可空列。存量工单 plan_node_id 为 NULL，行为一字不改。
--
-- 修订链的存法是「每次修订一整份快照」：计划头一行 + 该修订下的全部节点行。
-- 读最新用 MAX(revision)，读历史给具体号。一次行动的修订次数是个位数到几十，
-- 这点冗余换来的是「那一版当时长什么样」永远说得清。

CREATE TABLE IF NOT EXISTS action_plans (
  owner         VARCHAR(191) NOT NULL,
  project_id    VARCHAR(64)  NOT NULL,
  revision      BIGINT UNSIGNED NOT NULL,
  objective     TEXT NOT NULL,
  -- 这一版是怎么来的：初次产出 / 某次评估后的修订 / 用户改的。
  origin        VARCHAR(32)  NOT NULL,
  -- 领队这次改了什么（自由文本，给人看）。没有它，用户看到计划变了却不知道为什么。
  origin_detail TEXT NULL,
  created_at    DATETIME(6)  NOT NULL,
  PRIMARY KEY (owner, project_id, revision),
  CONSTRAINT fk_action_plan_project
    FOREIGN KEY (project_id) REFERENCES action_projects(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS action_plan_nodes (
  owner                    VARCHAR(191) NOT NULL,
  project_id               VARCHAR(64)  NOT NULL,
  plan_revision            BIGINT UNSIGNED NOT NULL,
  -- node_id 跨修订稳定：同一个节点在多次修订里是同一个标识，状态因此能一路继承下来。
  node_id                  VARCHAR(64)  NOT NULL,
  objective                TEXT NOT NULL,
  -- 验收标准在本版只作提示文本与领队评估判据，不做成可机验的证据义务（拍板事项 3）。
  acceptance_criteria_json JSON NOT NULL,
  concurrency_safe         BOOLEAN NOT NULL DEFAULT FALSE,
  -- 目标从「建单时钉死」改为「派发时决议」：节点持有推荐与降级候选，
  -- 工单在创建那一刻才定下唯一目标并写死（工单不可改派这条不变量没动）。
  recommended_targets_json JSON NOT NULL,
  fallback_targets_json    JSON NOT NULL,
  depends_on_json          JSON NOT NULL,
  state                    VARCHAR(32)  NOT NULL,
  -- 当前执行实例。重试或换降级目标会指向一张新工单——节点还是同一个节点。
  work_order_id            VARCHAR(64)  NULL,
  created_at               DATETIME(6)  NOT NULL,
  updated_at               DATETIME(6)  NOT NULL,
  PRIMARY KEY (owner, project_id, plan_revision, node_id),
  KEY idx_action_plan_node_order (owner, work_order_id),
  CONSTRAINT fk_action_plan_node_plan
    FOREIGN KEY (owner, project_id, plan_revision)
    REFERENCES action_plans(owner, project_id, revision) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

-- 工单降为「计划节点的一次执行实例」。可空：不属于任何计划的工单（委托任务、历史数据）
-- 原样工作，一个字没改。
ALTER TABLE work_orders
  ADD COLUMN plan_node_id VARCHAR(64) NULL AFTER project_id;
