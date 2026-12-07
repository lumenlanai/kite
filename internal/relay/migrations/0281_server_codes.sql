CREATE TABLE server_codes (
  id VARCHAR(64) NOT NULL PRIMARY KEY,
  owner VARCHAR(255) NOT NULL,
  target_id VARCHAR(258) NOT NULL,
  kind ENUM('checkin','enroll') NOT NULL,
  code_hash CHAR(64) NOT NULL,
  gen BIGINT NOT NULL,
  expires_at_ms BIGINT NOT NULL,
  failures INT NOT NULL DEFAULT 0,
  script_fetches INT NOT NULL DEFAULT 0,
  claimed_at_ms BIGINT NULL,
  UNIQUE KEY uq_server_codes_hash (code_hash),
  UNIQUE KEY uq_server_codes_generation (owner, target_id, kind, gen)
);
