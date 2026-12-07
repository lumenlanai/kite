-- Durable exactly-once finalization for session-end operational reporting and
-- terminal traffic settlement.  Traffic updates and traffic_applied_at are committed
-- in one MySQL transaction; ops uses a stable reportId for downstream idempotency.
CREATE TABLE IF NOT EXISTS terminal_session_finalization (
  finalization_key   VARCHAR(191) NOT NULL,
  session_id         VARCHAR(191) NOT NULL,
  machine_id         VARCHAR(191) NOT NULL,
  code               VARCHAR(191) NOT NULL DEFAULT '',
  ops_event          JSON NOT NULL,
  traffic_event      JSON NULL,
  shell_audit        JSON NULL,
  session_notification JSON NULL,
  payload_sha        CHAR(64) NOT NULL,
  status             VARCHAR(16) NOT NULL DEFAULT 'pending',
  attempts           INT UNSIGNED NOT NULL DEFAULT 0,
  available_at       DATETIME(6) NOT NULL,
  lease_owner        VARCHAR(191) NULL,
  lease_until        DATETIME(6) NULL,
  last_error         TEXT NULL,
  traffic_applied_at DATETIME(6) NULL,
  ops_applied_at     DATETIME(6) NULL,
  created_at         DATETIME(6) NOT NULL,
  updated_at         DATETIME(6) NOT NULL,
  applied_at         DATETIME(6) NULL,
  PRIMARY KEY (finalization_key),
  KEY idx_terminal_finalization_ready (status, available_at, lease_until, created_at),
  KEY idx_terminal_finalization_session (session_id, created_at),
  KEY idx_terminal_finalization_applied (status, applied_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

-- shell.close is a security audit boundary.  The stable finalization key is written to
-- audit_log.target; this generated nullable key makes only those lifecycle audits
-- globally idempotent.  Historical/other audit rows produce NULL and remain append-only
-- without a uniqueness constraint.
ALTER TABLE audit_log
  ADD COLUMN shell_close_dedupe_key VARCHAR(191)
    GENERATED ALWAYS AS (
      CASE WHEN kind = 'shell.close' AND target <> '' THEN target ELSE NULL END
    ) VIRTUAL,
  ALGORITHM=INSTANT;

ALTER TABLE audit_log
  ADD UNIQUE KEY uq_audit_shell_close_dedupe (shell_close_dedupe_key),
  ALGORITHM=INPLACE,
  LOCK=NONE;
