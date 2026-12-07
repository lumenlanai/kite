-- 0041 · history.window 最新状态投影。
-- 反向窗口只需稀疏读取 todo/subagents/session.file/turn.done；复合索引避免为
-- 每次打开会话扫描其全部 turn.delta/tool transcript。应用查询另受 4096 条 / 8 MiB
-- fail-closed 上界保护；索引只优化候选集，不替代资源上限。迁移框架保证只执行一次。
CREATE INDEX idx_session_events_state ON session_events (session_id, type, seq);
