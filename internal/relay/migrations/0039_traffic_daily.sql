-- 0039 按天按 owner 的计费流水表（v0.6.7 plan08 流量计费周期化 + OSS 计入）。
--   缘起：traffic_monthly 按自然月字符串主键（period VARCHAR(7)='YYYY-MM'）、无逐笔时间线 → **无法按订阅计费周期
--   区间聚合**；且 OSS 传输（跨机文件 + web 文件抽屉）无 session 维度、当前完全不计入。
--   本表：PTY 上下行 + OSS 传输**都双写**（owner+day 维度，无 session）。计费判定按订阅周期区间
--     SUM(bytes) WHERE account_id=? AND day∈[periodStart, periodEnd)。
--   traffic_monthly 保留原样（session/machine 明细面板 TrafficPanel 继续用，零回归）——它是「明细账」，
--   traffic_daily 是「计费账」，两账并存、口径一致（同一 Add 双写）。
--
-- GTID-safe（阿里云 RDS 强一致，见 0008 Error 3775 教训、0019 实证）：常量 DEFAULT（CURRENT_TIMESTAMP
-- 同 0011 traffic_monthly.updated_at 已在生产验证，非表达式/生成列）。迁移框架按 schema_migrations 只跑一次。
CREATE TABLE IF NOT EXISTS traffic_daily (
    account_id VARCHAR(191) NOT NULL,            -- owner（计费主体；空=无主机器不计费，调用方守门不落空 owner 行）
    day        DATE         NOT NULL,            -- UTC 日桶（'2026-07-16'）
    bytes      BIGINT       NOT NULL DEFAULT 0,  -- 该 owner 当天累计计费字节（PTY 上下行 + OSS 传输）
    updated_at TIMESTAMP    NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
    PRIMARY KEY (account_id, day),
    KEY idx_daily_acct (account_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
