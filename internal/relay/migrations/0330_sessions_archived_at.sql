-- sessions.archived_at：会话结束后被收起归档的时刻。有值 = 不再加载进内存、不进对话列表，但对话历史保留。
ALTER TABLE sessions ADD COLUMN archived_at DATETIME(6) NULL;
CREATE INDEX idx_sessions_task_archived ON sessions (task_id, archived_at);
