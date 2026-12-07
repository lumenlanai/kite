-- 0031 操作密码（二级密码）高危二次确认门（v0.4.3 plan02·Path P 纯产品安全，非等保因子）：
-- 把不可满足的 TOTP step-up 重构为 6 位数字操作密码，挂「删机器 / 发起分享」等高危动作。
-- pin_hash = argon2id PHC 串（自带盐 + 参数、单向不可逆）——不同于 stepup_totp 的 secret_enc（明文需加密），
-- 操作密码直存哈希、无需 SecretBox。放行窗口（grant）与失败锁定纯内存（重启重挑战可接受），不建表。
-- GTID-safe：常量 DEFAULT；时间默认 NOW(6) 函数默认（RDS 允许）。
-- 退役 stepup_totp 走后续 DROP 迁移（增量 1b）——本迁移只加表、不动旧表，向后兼容、可分步部署。

CREATE TABLE IF NOT EXISTS op_password (
  account_id VARCHAR(191) NOT NULL,
  pin_hash   VARCHAR(255) NOT NULL,
  created_at DATETIME(6)  NOT NULL DEFAULT NOW(6),
  updated_at DATETIME(6)  NOT NULL DEFAULT NOW(6),
  PRIMARY KEY (account_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
