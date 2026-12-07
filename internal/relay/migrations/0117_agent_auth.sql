CREATE TABLE IF NOT EXISTS agent_auth_devices (
    device_hash CHAR(64) NOT NULL PRIMARY KEY,
    user_hash CHAR(64) NOT NULL UNIQUE,
    payload JSON NOT NULL,
    expires_at DATETIME(6) NOT NULL,
    INDEX agent_auth_device_expiry (expires_at)
);
CREATE TABLE IF NOT EXISTS agent_credentials (
    id VARCHAR(80) NOT NULL PRIMARY KEY,
    owner VARCHAR(160) NOT NULL,
    token_hash CHAR(64) NOT NULL UNIQUE,
    payload JSON NOT NULL,
    INDEX agent_credentials_owner (owner)
);
CREATE TABLE IF NOT EXISTS agent_start_previews (
    token_hash CHAR(64) NOT NULL PRIMARY KEY,
    payload JSON NOT NULL,
    expires_at DATETIME(6) NOT NULL,
    INDEX agent_start_preview_expiry (expires_at)
);
