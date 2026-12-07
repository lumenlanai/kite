-- v0.15.4：机器「一直有会话在跑、更新落不了地」的等待起点落库。v0.15.1 起这个起点只在 relay 内存里，每次 relay
-- 重启（每次发布两次）都从头计，按天多次发布时「等满 24 小时就提醒主人」实际上永远到不了。
-- 一台机器一行：since 从第一次看到它落后于目标版本且有会话在跑算起，跨目标版本连续计，直到它追上目标版本才删；
-- notified_target / notified_at 记最近一次提醒（同一目标版本只提醒一次，同一台机器 24 小时内最多一次）。
CREATE TABLE IF NOT EXISTS machine_upgrade_waiting (
 machine_id VARCHAR(191) NOT NULL,
 since DATETIME(6) NOT NULL,
 notified_target VARCHAR(64) NOT NULL DEFAULT '',
 notified_at DATETIME(6) NULL,
 updated_at DATETIME(6) NOT NULL,
 PRIMARY KEY (machine_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
