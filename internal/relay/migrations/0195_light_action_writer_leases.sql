-- Separate from 0190: explicit rename state and rollback/writer coordination.
ALTER TABLE agent_tasks ADD COLUMN title_custom TINYINT(1) NOT NULL DEFAULT 0;
CREATE TABLE IF NOT EXISTS light_action_writer_gate (
 id TINYINT NOT NULL PRIMARY KEY,
 maintenance_owner VARCHAR(64) NOT NULL DEFAULT '',
 maintenance_until DATETIME(6) NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
INSERT IGNORE INTO light_action_writer_gate (id) VALUES (1);
CREATE TABLE IF NOT EXISTS light_action_writer_leases (
 id VARCHAR(64) NOT NULL PRIMARY KEY,
 lease_until DATETIME(6) NOT NULL,
 KEY idx_light_writer_expiry (lease_until)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
