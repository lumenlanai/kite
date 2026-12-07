-- Additive: old relays ignore this registry and keep their existing journals.
CREATE TABLE IF NOT EXISTS mcp_derived_keys (
 owner_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 caller VARCHAR(160) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 tool VARCHAR(96) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 content_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 `key` VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 created_at DATETIME(3) NOT NULL,
 PRIMARY KEY (owner_hash, caller, tool, content_hash),
 KEY idx_mcp_derived_keys_expiry (created_at)
);
