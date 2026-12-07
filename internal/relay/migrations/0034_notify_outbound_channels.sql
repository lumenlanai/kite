-- 0034 通知外发渠道（v0.5.0 plan 10·群机器人 webhook 首发）：per-owner 配置的群机器人 incoming webhook，
-- 把待授权等事件出站推到飞书/企微/钉钉群（全出站、零入站红线不破）。
-- webhook URL / 加签 secret 是敏感数据 → 加密落库（*_enc VARBINARY，AES-256-GCM，复用 [plan08 E4] SecretBox），
-- 明文列仅 dev 未配密钥兜底。events 存逗号分隔事件键（当前仅 authz_pending）。
-- GTID-safe：常量 DEFAULT + NOW(6)。逐句以 ';' 分隔。

CREATE TABLE IF NOT EXISTS notify_outbound_channel (
  id               VARCHAR(64)  NOT NULL,
  owner            VARCHAR(191) NOT NULL,
  provider         VARCHAR(32)  NOT NULL,          -- feishu / wecom / dingtalk
  webhook_url      TEXT         NULL,              -- dev 明文兜底（未配密钥）；prod 应空、真值在 webhook_url_enc
  webhook_url_enc  VARBINARY(2048) NULL,           -- 加密的 webhook URL（AES-256-GCM）
  secret           VARCHAR(255) NULL,              -- dev 明文兜底
  secret_enc       VARBINARY(1024) NULL,           -- 加密的加签 secret
  events           VARCHAR(255) NOT NULL DEFAULT '', -- 订阅事件键，逗号分隔（authz_pending,...）
  enabled          TINYINT(1)   NOT NULL DEFAULT 1,
  created_at       DATETIME(6)  NOT NULL DEFAULT NOW(6),
  PRIMARY KEY (id),
  KEY idx_outbound_owner (owner)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
