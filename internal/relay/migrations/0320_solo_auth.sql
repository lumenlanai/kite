CREATE TABLE IF NOT EXISTS solo_admin (
    singleton TINYINT UNSIGNED NOT NULL PRIMARY KEY,
    actor VARCHAR(64) NOT NULL,
    password_hash VARCHAR(255) NOT NULL DEFAULT '',
    credential_version BIGINT UNSIGNED NOT NULL DEFAULT 0
) ENGINE=InnoDB;

CREATE TABLE IF NOT EXISTS solo_sessions (
    session_hash CHAR(64) CHARACTER SET ascii NOT NULL PRIMARY KEY,
    credential_version BIGINT UNSIGNED NOT NULL,
    expires_at BIGINT NOT NULL,
    INDEX solo_sessions_expiry (expires_at)
) ENGINE=InnoDB;
