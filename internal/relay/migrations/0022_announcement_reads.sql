-- 0022 公告已读（plan 03 WS6）。复合 PK (account_id, announcement_id)——每账号对每条公告至多一行已读记录。
-- 公告未读数 = 命中受众的活跃公告 − 本表已读集（lazy 合并，[plan 03 §3.3]）。read_at 落库 → 跨设备持久（红线）。
--
-- GTID-safe：常量 DEFAULT；read_at 用 NOW(6) 函数默认；CREATE TABLE IF NOT EXISTS 幂等 + utf8mb4。
-- 标已读用 INSERT ... ON DUPLICATE KEY UPDATE read_at=read_at（幂等：重复标不报错、不刷时间）。

CREATE TABLE IF NOT EXISTS announcement_reads (
  account_id      VARCHAR(191) NOT NULL,
  announcement_id VARCHAR(191) NOT NULL,
  read_at         DATETIME(6)  NOT NULL DEFAULT NOW(6),
  PRIMARY KEY (account_id, announcement_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
