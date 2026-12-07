-- 0006 审批 Inbox 持久化（[plan 07 WS-2 / B2]）：relay 重启不丢待决审批、卡审批会话不被误杀。
-- approvals_pending：待决审批（payload 存整条 wire.PermissionRequest JSON，含 command 全文）；
--   按 session_id 建索引供重启 reconcile 关联「哪些会话卡在审批」。
-- approvals_resolved：已落定流水（与审计正交，仅 Inbox 右栏「今日已处理」回放）。

CREATE TABLE IF NOT EXISTS approvals_pending (
    req_id     VARCHAR(191) PRIMARY KEY,
    session_id VARCHAR(191) NOT NULL DEFAULT '',
    machine_id VARCHAR(191) NOT NULL DEFAULT '',
    agent      VARCHAR(191) NOT NULL DEFAULT '',
    payload    JSON NOT NULL,
    at         DATETIME(6) NOT NULL
);

CREATE INDEX idx_approvals_pending_session ON approvals_pending (session_id);

CREATE TABLE IF NOT EXISTS approvals_resolved (
    req_id     VARCHAR(191) NOT NULL,
    machine_id VARCHAR(191) NOT NULL DEFAULT '',
    agent      VARCHAR(191) NOT NULL DEFAULT '',
    command    TEXT NOT NULL,
    decision   VARCHAR(191) NOT NULL DEFAULT '',
    at         DATETIME(6) NOT NULL,
    PRIMARY KEY (req_id, at)
);

CREATE INDEX idx_approvals_resolved_at ON approvals_resolved (at DESC);
