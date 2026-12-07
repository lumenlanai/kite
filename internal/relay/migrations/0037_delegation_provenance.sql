-- 0037 给 ③delegation 补 provenance 列（v0.6.3 plan11·点对点委派生命周期与会话解耦）。
--
-- 根因：delegation 一张表混装两种来源两种生命周期，无来源标记 → attach 联动装的行与用户直设常设行
-- 因同 (owner,controller,target) upsert 成同一行，attach/会话终结 reclaim 时把常设行也误收（用户报「常设授权消失」）。
--
-- provenance 分形态（只有 attach-linked 是临时、随会话/接入终结收回）：
--   authz-center    = 授权中心手动设立 → 持久，仅显式撤销 / expiry 到期失效。
--   attach-approved = 接入审批「始终允许」→ 持久（治缺陷②「始终名不副实」）。
--   attach-linked   = 接管联动 / 审批「允许一次」→ 随本 attach/会话终结 reclaim 收回。
--
-- 既有行零丢失：缺省 'authz-center'（按常设对待，绝不被会话终结误收）——安全侧默认，符合 plan11 定稿。
-- MySQL 8.4 不支持 `ADD COLUMN IF NOT EXISTS`（MariaDB 语法）；迁移框架按 schema_migrations 只跑一次，裸 ALTER 幂等安全（同 0018 教训）。
-- GTID-safe：常量 DEFAULT（非表达式 / 非生成列，不触 Error 3775）。

ALTER TABLE delegation ADD COLUMN provenance VARCHAR(32) NOT NULL DEFAULT 'authz-center';
