-- Account deletion facts are independent of business rows and survive retries.
-- Targets contain machine ids / object keys only while deletion is unfinished.
CREATE TABLE IF NOT EXISTS account_deletion_fences (
 owner_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
 targets JSON NOT NULL,
 stage VARCHAR(24) NOT NULL,
 updated_at DATETIME(6) NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS account_deletion_receipts (
 event_id CHAR(36) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
 payload_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 owner_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 stage VARCHAR(24) NOT NULL,
 updated_at DATETIME(6) NOT NULL,
 INDEX account_deletion_owner (owner_hash)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
CREATE TABLE IF NOT EXISTS account_deletion_quarantine (
 message_id VARCHAR(80) PRIMARY KEY,
 payload_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 reason VARCHAR(48) NOT NULL,
 created_at DATETIME(6) NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

-- Owner is recorded with the original command claim; never reconstructed on read.
ALTER TABLE session_tool_commands ADD COLUMN owner_hash CHAR(64) NULL;
CREATE INDEX idx_session_command_owner ON session_tool_commands (owner_hash);
CREATE INDEX idx_session_command_created ON session_tool_commands (created_at);
