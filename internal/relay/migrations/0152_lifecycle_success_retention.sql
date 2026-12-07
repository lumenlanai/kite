-- Successful receipts expire after a bounded retention window; failed and unfinished actions remain.
-- CREATE INDEX（不是 ALTER … ADD INDEX）：迁移器认得这一种写法，进程死在建索引之后、记账之前时，重启先查索引在不在再补账，不撞「索引已存在」。
CREATE INDEX idx_lifecycle_retention ON lifecycle_actions (state, updated_at, id);
