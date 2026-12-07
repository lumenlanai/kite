-- 0011 会话月度流量（会员计价底座）：relay 计量每会话经手的上下行 PTY 字节，周期 flush UPSERT 累加进来。
-- 粒度 = (period 月, session) 一行，带 account / machine 归属列以便按账号 / 机器 GROUP BY roll-up 出账。
-- 跨月会话在不同 period 各占一行。bytes_* 为该会话该月累计字节（下行=relay→web 输出镜像、上行=web 输入）。
CREATE TABLE IF NOT EXISTS traffic_monthly (
    period      VARCHAR(7)   NOT NULL,            -- '2026-06'（UTC 月桶）
    session_id  VARCHAR(191) NOT NULL,
    account_id  VARCHAR(191) NOT NULL DEFAULT '', -- owner（空=无主机器的会话）
    machine_id  VARCHAR(191) NOT NULL DEFAULT '',
    bytes_down  BIGINT       NOT NULL DEFAULT 0,
    bytes_up    BIGINT       NOT NULL DEFAULT 0,
    updated_at  TIMESTAMP    NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
    PRIMARY KEY (period, session_id),
    KEY idx_traffic_account (period, account_id),
    KEY idx_traffic_machine (period, machine_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
