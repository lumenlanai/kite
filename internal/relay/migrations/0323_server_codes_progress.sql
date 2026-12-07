ALTER TABLE server_codes
  ADD COLUMN ended_reason VARCHAR(16) NULL,
  ADD COLUMN machine_id VARCHAR(64) NULL,
  ADD COLUMN last_fetch_at_ms BIGINT NULL;
