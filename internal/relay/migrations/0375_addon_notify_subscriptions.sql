-- 0375 通知渠道订阅（v0.55.0 核心通知渠道契约）：每个 owner 对一个声明了 notify 的
-- 已装插件保存开关与订阅事件；投递状态与脱敏错误码同表。加列前先看一眼，迁移可重入。

CREATE TABLE IF NOT EXISTS addon_notify_subscriptions (
  owner                 VARCHAR(191) NOT NULL,
  install_id            VARCHAR(64)  NOT NULL,
  enabled               TINYINT(1)   NOT NULL DEFAULT 0,
  events_json           TEXT         NOT NULL,
  last_delivered_at_ms  BIGINT       NOT NULL DEFAULT 0,
  last_error_code       VARCHAR(64)  NOT NULL DEFAULT '',
  last_error_at_ms      BIGINT       NOT NULL DEFAULT 0,
  updated_at_ms         BIGINT       NOT NULL,
  skipped_count         BIGINT       NOT NULL DEFAULT 0,
  last_skipped_at_ms    BIGINT       NOT NULL DEFAULT 0,
  PRIMARY KEY (owner, install_id),
  KEY idx_addon_notify_owner_enabled (owner, enabled),
  KEY idx_addon_notify_install (install_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

ALTER TABLE notify_outbound_channel ADD COLUMN migrated_install_id VARCHAR(64) NULL;

CREATE INDEX idx_notify_outbound_owner_migrated ON notify_outbound_channel (owner, migrated_install_id);
