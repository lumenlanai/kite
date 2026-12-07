-- Ordinary file transfer cleanup survives relay restart. Cache bytes stay in OSS.
CREATE TABLE IF NOT EXISTS file_xfer_objects (
 ref CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL PRIMARY KEY,
 object_key VARCHAR(512) NOT NULL,
 scope_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 digest VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '',
 size_bytes BIGINT NOT NULL DEFAULT 0,
 expires_at DATETIME(3) NOT NULL,
 INDEX idx_file_xfer_expiry (expires_at,ref)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
