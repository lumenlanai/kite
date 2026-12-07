-- 账号的「使用方式」偏好（段二 S2-5）：极客模式（原样终端）/ 轻松模式（对话视图）。
--
-- ui_mode：'geek' / 'easy'；NULL = 这个账号还没选过（首次登录出选择框）。没有这一行与 NULL 同义，不回填。
-- revision：每写一次加一，写入带 expected 做 CAS，读到之后别处改过就拒绝、不覆盖；0 = 从没写过。
-- last_write_key：最近一次写入的幂等键（按调用身份加了前缀），同键重放回原结果、不再写第二遍。
-- updated_by：'user:<账号>' 或 'agent:<凭据>'，界面据此提示「由智能体设置」。
-- 普通可撤回的设置，不走确认票。纯加法，旧镜像不读这张表，回退安全。
CREATE TABLE IF NOT EXISTS account_ui_prefs (
 owner VARCHAR(191) NOT NULL,
 ui_mode VARCHAR(8) NULL,
 revision BIGINT UNSIGNED NOT NULL,
 last_write_key VARCHAR(191) NOT NULL DEFAULT '',
 updated_by VARCHAR(191) NOT NULL DEFAULT '',
 updated_at DATETIME(6) NOT NULL,
 PRIMARY KEY (owner)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
