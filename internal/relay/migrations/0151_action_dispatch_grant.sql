-- 行动内派任务对话只授权一次（牵线 H-3）。
--
-- agent_task_dispatchers：谁派出了这条行动（会话里的智能体 → 那个会话；远程凭据 → 那枚凭据）。
--   由 relay 按调用身份记下，调用方自报的不作数；网页新建的行动没有这一行（派发者就是用户本人）。
--   结束他人的行动只认「当前主对话 / 这里记下的派发者 / 用户本人」。
-- agent_task_dispatch_grants：用户对一条行动签下的授权票，每条行动至多一张（重新授权覆盖旧票、用量重新计）。
--   票随行动持久、随行动结束失效（不单独存到期时间）；收回只写 revoked_at，不删行，留审计。
CREATE TABLE IF NOT EXISTS agent_task_dispatchers (
 task_id VARCHAR(64) NOT NULL,
 owner VARCHAR(191) NOT NULL,
 by_session VARCHAR(160) NOT NULL DEFAULT '',
 by_credential VARCHAR(191) NOT NULL DEFAULT '',
 created_at DATETIME(6) NOT NULL,
 PRIMARY KEY (task_id),
 KEY idx_agent_task_dispatchers_owner (owner)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS agent_task_dispatch_grants (
 task_id VARCHAR(64) NOT NULL,
 owner VARCHAR(191) NOT NULL,
 grant_id VARCHAR(64) NOT NULL,
 max_members INT NOT NULL,
 used_members INT NOT NULL DEFAULT 0,
 machines_json JSON NOT NULL,
 agents_json JSON NOT NULL,
 tiers_json JSON NOT NULL,
 granted_by VARCHAR(191) NOT NULL DEFAULT '',
 via VARCHAR(24) NOT NULL DEFAULT '',
 created_at DATETIME(6) NOT NULL,
 revoked_at DATETIME(6) NULL,
 revoked_by VARCHAR(191) NOT NULL DEFAULT '',
 PRIMARY KEY (task_id),
 UNIQUE KEY uq_agent_task_dispatch_grants_id (grant_id),
 KEY idx_agent_task_dispatch_grants_owner (owner)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
