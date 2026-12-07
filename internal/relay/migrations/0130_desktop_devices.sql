-- AF desktop devices; 0128/0129 are reserved for AC/AD.
CREATE TABLE IF NOT EXISTS devices (
 device_id VARCHAR(40) CHARACTER SET ascii COLLATE ascii_bin NOT NULL PRIMARY KEY,
 public_key VARCHAR(100) CHARACTER SET ascii COLLATE ascii_bin NOT NULL UNIQUE,
 owner VARCHAR(191) NOT NULL DEFAULT '',
 status VARCHAR(16) NOT NULL,
 data_json JSON NOT NULL,
 created_ip_hash CHAR(64) NOT NULL DEFAULT '',
 pair_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL UNIQUE,
 pair_expires BIGINT NOT NULL DEFAULT 0,
 challenge_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL UNIQUE,
 pair_failures INT NOT NULL DEFAULT 0,
 pair_window BIGINT NOT NULL DEFAULT 0,
 pair_rotations INT NOT NULL DEFAULT 0,
 INDEX devices_owner (owner, status)
);
CREATE TABLE IF NOT EXISTS device_nonces (
 device_id VARCHAR(40) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 nonce VARCHAR(24) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 expires_at BIGINT NOT NULL,
 PRIMARY KEY (device_id, nonce), INDEX device_nonces_expiry (expires_at)
);
CREATE TABLE IF NOT EXISTS device_limits (
 limit_key CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL PRIMARY KEY,
 window_start BIGINT NOT NULL,
 used INT NOT NULL
);
CREATE TABLE IF NOT EXISTS device_traffic (
 owner VARCHAR(191) NOT NULL,
 device_id VARCHAR(40) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 day_key DATE NOT NULL,
 up_bytes BIGINT NOT NULL DEFAULT 0,
 down_bytes BIGINT NOT NULL DEFAULT 0,
 audio_up_bytes BIGINT NOT NULL DEFAULT 0,
 host_bytes BIGINT NOT NULL DEFAULT 0,
 turns BIGINT NOT NULL DEFAULT 0,
 audio_ms BIGINT NOT NULL DEFAULT 0,
 PRIMARY KEY (owner, device_id, day_key)
);

CREATE TABLE IF NOT EXISTS device_attention_notices (
 owner VARCHAR(191) NOT NULL,
 item_hash CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 noticed_at BIGINT NOT NULL,
 PRIMARY KEY(owner,item_hash)
);

-- Persist observed waiting episodes independently from ephemeral session lamps.
CREATE TABLE IF NOT EXISTS device_prompt_episodes (
 owner VARCHAR(191) NOT NULL,
 session_id VARCHAR(191) NOT NULL,
 active BOOLEAN NOT NULL DEFAULT FALSE,
 episode BIGINT UNSIGNED NOT NULL DEFAULT 0,
 PRIMARY KEY(owner,session_id)
);
