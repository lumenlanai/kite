-- v0.15.2：派发者正在等事件的租约。relay 重启会丢掉内存里的在途等待，而调用方（尤其旧版 daemon 上的）
-- 可能还挂着那次调用直到超时；重启后按租约继续视为「在等」，事件只交给等待方，不往终端多推一次。
CREATE TABLE IF NOT EXISTS agent_wait_leases (
 lease_id VARCHAR(64) NOT NULL,
 owner VARCHAR(191) NOT NULL,
 session_id VARCHAR(160) NOT NULL,
 by_default TINYINT(1) NOT NULL,
 sessions_json JSON NOT NULL,
 filter_json JSON NOT NULL,
 expires_at DATETIME(6) NOT NULL,
 PRIMARY KEY (lease_id),
 KEY idx_wait_lease_session (owner, session_id),
 KEY idx_wait_lease_expires (expires_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
