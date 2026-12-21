-- 0369 托管观察与有限次定时器（v0.49.15）。只做加法：三张新表、sessions 加一列；回退二进制即可，表和列都无害。
-- session_watches：成员交给云鸢在它自己的电脑上代跑的命令（relay 只存与转发，从不执行）。
CREATE TABLE IF NOT EXISTS session_watches (
 id VARCHAR(40) NOT NULL PRIMARY KEY, owner VARCHAR(191) NOT NULL, session_id VARCHAR(191) NOT NULL, run_id VARCHAR(64) NOT NULL DEFAULT '',
 action_id VARCHAR(64) NULL, machine_id VARCHAR(191) NOT NULL, label VARCHAR(255) NOT NULL DEFAULT '', command TEXT NULL,
 steps JSON NULL, shell VARCHAR(16) NOT NULL DEFAULT 'auto', workdir TEXT NULL, log_path TEXT NULL,
 state VARCHAR(24) NOT NULL, reason VARCHAR(48) NOT NULL DEFAULT '', not_executed TINYINT(1) NOT NULL DEFAULT 0, exit_code INT NULL,
 tail MEDIUMBLOB NULL, tail_bytes INT NOT NULL DEFAULT 0, tail_truncated TINYINT(1) NOT NULL DEFAULT 0, redacted TINYINT(1) NOT NULL DEFAULT 0,
 log_truncated TINYINT(1) NOT NULL DEFAULT 0, step_k TINYINT NOT NULL DEFAULT 0, step_n TINYINT NOT NULL DEFAULT 0,
 steps_result JSON NULL, progress VARCHAR(255) NULL, paused_until_ms BIGINT NULL, idem_key VARCHAR(80) NULL, args_hash CHAR(64) NOT NULL DEFAULT '',
 seq BIGINT NOT NULL DEFAULT 0, created_at_ms BIGINT NOT NULL, started_at_ms BIGINT NULL, deadline_at_ms BIGINT NOT NULL, not_after_ms BIGINT NOT NULL,
 ended_at_ms BIGINT NULL, permission_kind VARCHAR(16) NOT NULL DEFAULT '',
 UNIQUE KEY session_watches_idem (session_id, idem_key), KEY session_watches_due (state, deadline_at_ms),
 KEY session_watches_session (session_id, state), KEY session_watches_machine (machine_id, state)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
-- session_timers：有限次定时器，只存在 relay。
CREATE TABLE IF NOT EXISTS session_timers (
 id VARCHAR(40) NOT NULL PRIMARY KEY, owner VARCHAR(191) NOT NULL, session_id VARCHAR(191) NOT NULL, action_id VARCHAR(64) NULL,
 note VARCHAR(1200) NOT NULL DEFAULT '', delay_s INT NOT NULL, every_s INT NOT NULL DEFAULT 0, max_wakes TINYINT NOT NULL, fired TINYINT NOT NULL DEFAULT 0,
 next_at_ms BIGINT NOT NULL, state VARCHAR(16) NOT NULL, end_reason VARCHAR(32) NOT NULL DEFAULT '', idem_key VARCHAR(80) NULL, args_hash CHAR(64) NOT NULL DEFAULT '',
 created_at_ms BIGINT NOT NULL, ended_at_ms BIGINT NULL,
 UNIQUE KEY session_timers_idem (session_id, idem_key), KEY session_timers_due (state, next_at_ms), KEY session_timers_session (session_id, state)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
-- session_hold_wakes：待叫醒行。结局 / 每次触发与它同事务写入，之后按固定送达编号投递，relay 重启后补投。
CREATE TABLE IF NOT EXISTS session_hold_wakes (
 owner VARCHAR(191) NOT NULL, session_id VARCHAR(191) NOT NULL, delivery_id VARCHAR(191) NOT NULL, kind VARCHAR(8) NOT NULL, ref_id VARCHAR(40) NOT NULL,
 text MEDIUMTEXT NOT NULL, state VARCHAR(12) NOT NULL DEFAULT 'pending', created_at_ms BIGINT NOT NULL, settled_at_ms BIGINT NULL,
 PRIMARY KEY (owner, session_id, delivery_id), KEY session_hold_wakes_state (state, created_at_ms), KEY session_hold_wakes_session (session_id, state)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
-- 每个等待项事务里加 1；界面投影按它比较新旧，迟到的旧版本直接丢弃。
ALTER TABLE sessions ADD COLUMN holds_rev BIGINT NOT NULL DEFAULT 0;
