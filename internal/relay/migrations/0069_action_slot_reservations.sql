-- v0.9.1 plan 05：行动级并发预留与「等待名额」。
--
-- 纯新增：一张预留表 + action_projects 上四个可空列。存量行取默认值，行为一字不改。
--
-- 预留的主体是「一场行动要 N 个执行名额」，与既有的「某工单某次尝试」认领并列而不替代。
-- 主键就是 (owner, project_id)：一场行动至多一条，幂等因此是天然的。

CREATE TABLE IF NOT EXISTS action_slot_reservations (
  owner        VARCHAR(191) NOT NULL,
  project_id   VARCHAR(64)  NOT NULL,
  slots        INT UNSIGNED NOT NULL,
  demands_json JSON NOT NULL,
  lease_owner  VARCHAR(64)  NOT NULL,
  lease_until  DATETIME(6)  NOT NULL,
  created_at   DATETIME(6)  NOT NULL,
  updated_at   DATETIME(6)  NOT NULL,
  PRIMARY KEY (owner, project_id),
  KEY idx_action_reservation_lease (owner, lease_until),
  CONSTRAINT fk_action_reservation_project
    FOREIGN KEY (project_id) REFERENCES action_projects(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

-- 等待名额是一个**显式**状态，不再让行动静默僵在「进行中」。
--   resource_wait_since：这一轮等待从什么时候开始，用来判断要不要问人。
--   resource_wait_reason：稳定原因码（谁占了、缺哪一层），界面据此说人话。
--   resource_wait_detail：还差几个、被占多少，供界面如实呈现。
--   resource_wait_attempts：已重试几次，退避与次数上界都读它。
ALTER TABLE action_projects
  ADD COLUMN resource_wait_since    DATETIME(6)  NULL AFTER quota_resume_at,
  ADD COLUMN resource_wait_reason   VARCHAR(64)  NULL AFTER resource_wait_since,
  ADD COLUMN resource_wait_detail   VARCHAR(512) NULL AFTER resource_wait_reason,
  ADD COLUMN resource_wait_attempts INT UNSIGNED NOT NULL DEFAULT 0 AFTER resource_wait_detail;
