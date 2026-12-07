-- 0036 委派任务 attended 观测（v0.5.0 plan 09 §4）：attended 模式委派在目标机起真 TUI 会话，
-- DelegatedTask 挂上该会话 id（控制台据此打开实时终端）。加 session_id 列 + 索引（session.done 按它认回任务）。
-- GTID-safe：ADD COLUMN 常量 DEFAULT。逐句以 ';' 分隔。

ALTER TABLE delegated_task ADD COLUMN session_id VARCHAR(64) NOT NULL DEFAULT '';
ALTER TABLE delegated_task ADD KEY idx_deltask_session (session_id);
