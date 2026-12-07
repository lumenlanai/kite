-- v0.15.1：派出的会话有动静时，是否由云鸢提醒派发它的会话（默认提醒；只记显式设置过的会话）。
CREATE TABLE IF NOT EXISTS session_dispatch_notify (
 owner VARCHAR(191) NOT NULL,
 session_id VARCHAR(160) NOT NULL,
 enabled TINYINT(1) NOT NULL,
 updated_at DATETIME(6) NOT NULL,
 PRIMARY KEY (session_id),
 KEY idx_dispatch_notify_owner (owner)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

-- 派发事件协议 v1：同一派出会话在一次送达之前合并了几次动静（提醒里写「期间共 N 次」）。
ALTER TABLE agent_member_notice_queue ADD COLUMN merged INT NOT NULL DEFAULT 1;
