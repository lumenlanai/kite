-- 账号的「行动默认设置」（v0.24 UI 路插单）：新行动第一次启动时按它落成这条行动自己的审批方式与同时路数。
--
-- 没有这一行 = 现行为（逐个问、同时 10 路），不回填。
-- approval_mode：ask 逐个问 / auto 不逐个问。auto 是放宽用户确认：只有用户本人（网页，或在「等你决定」里同意智能体的申请）能写成 auto，
--   智能体经 MCP 只能直接写回 ask、或改同时路数（见 action_defaults.go）。
-- revision：每写一次加一，写入带 expected 做 CAS，读到之后别处改过就拒绝、不覆盖。
-- last_write_key：最近一次智能体写入的幂等键（按调用身份加了前缀），同键重放回原结果、不再写第二遍。
-- 纯加法，旧镜像不读这张表，回退安全。
CREATE TABLE IF NOT EXISTS account_action_defaults (
 owner VARCHAR(191) NOT NULL,
 revision BIGINT UNSIGNED NOT NULL,
 approval_mode VARCHAR(8) NOT NULL,
 max_concurrent INT NOT NULL,
 last_write_key VARCHAR(191) NOT NULL DEFAULT '',
 updated_by VARCHAR(191) NOT NULL DEFAULT '',
 updated_at DATETIME(6) NOT NULL,
 PRIMARY KEY (owner)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
