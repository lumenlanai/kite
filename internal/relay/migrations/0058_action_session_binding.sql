-- v0.7.0 M3：持久保存行动中心权威领队会话。
--
-- WorkOrder 的 worker session_id / attempt 已由 0057 持久化；本列补齐 project 侧的
-- orchestrator 身份，使 relay 重启后仍能 fail-close 校验 MCP 工具调用。

ALTER TABLE sessions
  ADD COLUMN action_project_id VARCHAR(64) NOT NULL DEFAULT '' AFTER started_by;

ALTER TABLE sessions
  ADD COLUMN action_work_order_id VARCHAR(64) NOT NULL DEFAULT '' AFTER action_project_id;

ALTER TABLE sessions
  ADD COLUMN action_role VARCHAR(16) NOT NULL DEFAULT '' AFTER action_work_order_id;

ALTER TABLE sessions
  ADD COLUMN action_attempt INT UNSIGNED NOT NULL DEFAULT 0 AFTER action_role;

ALTER TABLE action_projects
  ADD COLUMN orchestrator_session_id VARCHAR(64) NOT NULL DEFAULT '' AFTER limits_snapshot_json;

ALTER TABLE work_orders
  ADD COLUMN resource_plan_json JSON NULL AFTER workspace;

-- 冷却不能只靠调度前快照，否则两个并发领队会同时看到“已过冷却”后双双起跑。
-- 稳定仲裁行记录上次原子获租时刻，candidate demand 携带当前实时策略的冷却秒数。
ALTER TABLE action_resource_locks
  ADD COLUMN last_acquired_at DATETIME(6) NULL AFTER created_at;

ALTER TABLE resource_claim_demands
  ADD COLUMN cooldown_seconds INT UNSIGNED NOT NULL DEFAULT 0 AFTER capacity;

CREATE INDEX idx_action_project_orchestrator_session
  ON action_projects(owner, orchestrator_session_id);

CREATE INDEX idx_work_order_session
  ON work_orders(owner, session_id);
