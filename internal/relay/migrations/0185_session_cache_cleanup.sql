-- Keep columns on binary rollback; park session rows first (v0.24.4/runbook.md).
ALTER TABLE file_xfer_objects
 ADD COLUMN session_owner VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL DEFAULT '',
 ADD COLUMN session_id VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '',
 ADD COLUMN upload_expires_at DATETIME(3) NULL,
 ADD INDEX idx_cache_session (session_owner,session_id,ref);
