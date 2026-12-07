-- Relay state for a machine waiting for an update; values are validated by the repository.
ALTER TABLE machine_upgrade_waiting
  ADD COLUMN state VARCHAR(16) NOT NULL DEFAULT '',
  ADD COLUMN state_since DATETIME(6) NULL,
  ADD COLUMN scheduled_by VARCHAR(191) NOT NULL DEFAULT '',
  ADD COLUMN scheduled_until DATETIME(6) NULL,
  ADD COLUMN schedule_run_id VARCHAR(64) NOT NULL DEFAULT '';
