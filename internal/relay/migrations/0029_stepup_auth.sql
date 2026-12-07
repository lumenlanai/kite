-- 0029 高危动作 step-up 二次鉴别（v0.4.0 plan08 · 三级等保 E1）：TOTP secret 加密落库。
-- 高危动作（首次接机 / 删档 / 撤分享 / 开 shell）在 account JWT 之外要求二次鉴别（RFC 6238 TOTP）。
-- secret 绝不存明文：secret_enc = AES-256-GCM(TOTP secret)，密钥环境注入（与 0028 同一 SecretBox）。
-- step-up grant（放行窗口）与失败锁定状态纯内存（重启重挑战可接受），不建表。
-- GTID-safe：常量 DEFAULT；时间默认 NOW(6) 函数默认（RDS 允许）。

CREATE TABLE IF NOT EXISTS stepup_totp (
  account_id   VARCHAR(191)   NOT NULL,
  secret_enc   VARBINARY(256) NOT NULL,
  confirmed    TINYINT(1)     NOT NULL DEFAULT 0,
  created_at   DATETIME(6)    NOT NULL DEFAULT NOW(6),
  confirmed_at DATETIME(6)    NULL,
  PRIMARY KEY (account_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
