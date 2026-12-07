-- 账号派发分档策略（牵线 H-2）：把「哪类活派给哪家的哪个模型、想多深」存进账号，派会话时按档位预填。
--
-- 每个账号一行；policy_json = {"tiers":[{key,label,agent,model,effort}],"defaultTier":"..."}，
-- key 取闭词表（implement / design / review / chore / copy），值存各家 CLI 的原名，不在存的时候校验当下可用性。
-- revision 从 1 起、每次成功修改加 1，修改带 expectedRevision 比对（冲突不覆盖）；没有这一行 = 空策略，行为与此前一致。
CREATE TABLE IF NOT EXISTS account_dispatch_policy (
 owner VARCHAR(191) NOT NULL,
 revision BIGINT UNSIGNED NOT NULL,
 policy_json JSON NOT NULL,
 updated_at DATETIME(6) NOT NULL,
 updated_by VARCHAR(191) NOT NULL DEFAULT '',
 PRIMARY KEY (owner)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
