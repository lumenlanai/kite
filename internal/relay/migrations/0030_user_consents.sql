-- 0030 个人信息告知同意落库（v0.4.0 plan09 · 三级等保 E8）。per-account 每种政策一行，记录已同意
-- 版本 + 时间 + 留证（source_ip / ua），供合规复核「谁在何时同意了哪版政策」。
-- GTID-safe：全部常量 DEFAULT（禁表达式 DEFAULT，见 0008 Error 3775 教训 / 0027/0028 先例）；
-- agreed_at 由应用层写 NOW(6)（表无函数/表达式 DEFAULT，GTID 强一致下不拒）；CREATE TABLE IF NOT EXISTS
-- 幂等 + utf8mb4。改本表加列须同步 consent_repo_mysql.go 的 INSERT/Scan。
CREATE TABLE IF NOT EXISTS user_consents (
  account_id   VARCHAR(191) NOT NULL,
  policy_kind  VARCHAR(32)  NOT NULL,            -- privacy | terms | voice（语音敏感个人信息单独同意，接 plan07 R3）
  policy_ver   VARCHAR(32)  NOT NULL DEFAULT '', -- 已同意的版本号（POLICY_VERSIONS bump → 须重新同意）
  agreed_at    DATETIME(6)  NOT NULL DEFAULT '1970-01-01 00:00:00.000000', -- 应用层写 NOW(6)，常量 DEFAULT 兜 GTID
  source_ip    VARCHAR(64)  NOT NULL DEFAULT '', -- 留证（取证用，明文 IP 非敏感个人信息）
  ua           VARCHAR(256) NOT NULL DEFAULT '',
  PRIMARY KEY (account_id, policy_kind)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
