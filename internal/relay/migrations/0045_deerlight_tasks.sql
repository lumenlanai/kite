CREATE TABLE IF NOT EXISTS deerlight_tasks (
    task_id VARCHAR(191) NOT NULL PRIMARY KEY,
    owner VARCHAR(191) NOT NULL,
    run_id VARCHAR(191) NOT NULL,
    payload_hash CHAR(64) NOT NULL,
    req_id VARCHAR(191) NULL,
    task_json JSON NOT NULL,
    created_at DATETIME(6) NOT NULL,
    updated_at DATETIME(6) NOT NULL,
    UNIQUE KEY uq_deerlight_owner_run (owner, run_id),
    KEY idx_deerlight_req (req_id),
    KEY idx_deerlight_owner_updated (owner, updated_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;
