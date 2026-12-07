-- 0026 会话发起 actor 持久化（[plan10 WS-5 · BUG#2 修复④]）。
-- 此前 Session.StartedBy 仅内存态：relay 重启 Hydrate 从 DB 回填回落空串 → 归档归属
-- （archive_api.go archiveAccount）从 grantee 回落 OwnerOf(machine)=owner，grantee 起的会话归档
-- 被误归 owner（grantee 丢自己归档访问、归属失真）。持久化此列后跨重启归属正确。
--   started_by：发起本会话的 account sub（grantee 起=grantee；owner 起=owner；dev/bootstrap=空）。
-- 常量 DEFAULT（非表达式），兼容阿里云 RDS GTID 强一致（见 0008/0014 教训：表达式 DEFAULT 被拒）。

ALTER TABLE sessions ADD COLUMN started_by VARCHAR(191) NOT NULL DEFAULT '';
