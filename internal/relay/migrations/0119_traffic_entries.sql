-- Preserve daily historical totals; timestamped entries resolve partial cycle days.
-- No synthetic timestamps/backfill: old partial-day bytes cannot be attributed safely.
CREATE TABLE IF NOT EXISTS traffic_entries (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY,
    account_id VARCHAR(64) NOT NULL,
    recorded_at DATETIME(6) NOT NULL,
    bytes BIGINT NOT NULL,
    KEY idx_traffic_entries_account_time (account_id, recorded_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
