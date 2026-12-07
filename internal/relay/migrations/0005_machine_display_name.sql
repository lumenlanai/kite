-- 0005 机器显示名（[plan 11 WS-4]）：用户在网页端给机器起的别名。
-- 与 daemon 上报的 hostname 正交、独立持久——daemon 重连只更 hostname/workspace/last_seen，
-- 不覆盖 display_name。空串 = web 回退显示 hostname || id。
-- 注意：编号若与其它未合入迁移冲突，按 release 分支实际下一空号调整。

ALTER TABLE machines ADD COLUMN display_name VARCHAR(191) NOT NULL DEFAULT '';
