CREATE TABLE IF NOT EXISTS staged_attachments (
  id VARCHAR(191) NOT NULL,
  owner VARCHAR(191) NOT NULL,
  object_key VARCHAR(1024) NOT NULL,
  name VARCHAR(1024) NOT NULL,
  mime VARCHAR(255) NOT NULL,
  size BIGINT NOT NULL,
  expires_at DATETIME(6) NOT NULL,
  digest CHAR(64) NOT NULL DEFAULT '',
  caller_session_id VARCHAR(191) NOT NULL DEFAULT '',
  target_session_id VARCHAR(191) NOT NULL DEFAULT '',
  ready BOOLEAN NOT NULL DEFAULT TRUE,
  PRIMARY KEY (id),
  KEY idx_staged_attachments_owner_expiry (owner, expires_at),
  KEY idx_staged_attachments_expiry (expires_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

ALTER TABLE session_deliveries ADD COLUMN failed_attachments JSON NULL, ADD COLUMN staged_attachment_ids JSON NULL, ADD COLUMN staged_attachments_resolved BOOLEAN NOT NULL DEFAULT FALSE, ADD COLUMN staged_resolved_at DATETIME(6) NULL;
