-- 本计费周期「谁在耗流量」：按来源（会话 / 调试页「机器·端口」/ 文件传输）× 小时分桶的用量。
-- traffic_monthly 只有自然月一档，对不上订阅计费周期（可能从月中开始，也可能是日卡 / 年卡）；
-- 这张表带小时刻度，窗口边界误差不超过 1 小时。来源键沿用 traffic_monthly.session_id 的形态
-- （会话 id / dbg:<机器>:<端口> / file），不新造口径。
-- 不回填：此前的字节无法安全归到具体小时，宁可在界面上标成「此前的记录」，也不伪造时间。
CREATE TABLE IF NOT EXISTS traffic_source_hourly (
    account_id VARCHAR(191) NOT NULL,
    hour_start DATETIME     NOT NULL,            -- UTC 整点
    source_key VARCHAR(191) NOT NULL,
    machine_id VARCHAR(191) NOT NULL DEFAULT '',
    bytes_down BIGINT       NOT NULL DEFAULT 0,
    bytes_up   BIGINT       NOT NULL DEFAULT 0,
    PRIMARY KEY (account_id, hour_start, source_key)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
