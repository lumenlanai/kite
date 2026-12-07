-- v0.10.22：领队调用从开始即持久化，崩溃后 watchdog 能按 deadline 收敛；
-- 完整原始结果只供内部复盘，不进入 Web/MCP 安全投影。
ALTER TABLE action_lead_invocations
  ADD COLUMN deadline DATETIME(6) NULL,
  ADD COLUMN finished_at DATETIME(6) NULL,
  ADD COLUMN body_received BOOLEAN NOT NULL DEFAULT FALSE,
  ADD COLUMN raw_result MEDIUMTEXT NULL;
