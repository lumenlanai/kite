-- 行动列表按页取：已结束的行动按「结束时间从新到旧」翻页（升序索引同向倒扫），没结束的行动走 ended_at IS NULL。
-- 🔴 必须是升序索引：MySQL 8.0.13 在 (owner, ended_at DESC, id ASC) 倒序索引上读 OR 形式的游标条件会丢同一结束时间的并列行
-- （实测，见 docs/conventions/cursor-pagination.md）。只加索引，二进制回滚无需动。
-- CREATE INDEX（不是 ALTER … ADD INDEX）：迁移器认得这一种写法，进程死在建索引之后、记账之前时，重启先查索引在不在再补账，不撞「索引已存在」。
CREATE INDEX idx_agent_tasks_owner_ended ON agent_tasks (owner, ended_at, id);
