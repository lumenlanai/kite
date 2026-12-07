-- 0004 会话可读标题（[plan 11 WS-2]）。
-- title：首条 prompt 自动派生 / 用户手动改名；空串 = web 回退显示会话 id。
-- 注意：编号若与其它未合入迁移（如 P07 approvals）冲突，按 release 分支实际下一空号调整。

ALTER TABLE sessions ADD COLUMN title VARCHAR(512) NOT NULL DEFAULT '';
