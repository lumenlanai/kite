-- Reliable daemon lifecycle events must not wait for the external push gateway.
-- The terminal inbox first records this stable intent, then may mark the lifecycle
-- event applied.  A separate leased worker retries the gateway across relay restarts.
CREATE TABLE IF NOT EXISTS terminal_push_outbox (
  dedupe_key    VARCHAR(191) NOT NULL,
  event         JSON NOT NULL,
  payload_sha   CHAR(64) NOT NULL,
  status        VARCHAR(16) NOT NULL DEFAULT 'pending',
  attempts      INT UNSIGNED NOT NULL DEFAULT 0,
  available_at  DATETIME(6) NOT NULL,
  lease_owner   VARCHAR(191) NULL,
  lease_until   DATETIME(6) NULL,
  last_error    TEXT NULL,
  created_at    DATETIME(6) NOT NULL,
  updated_at    DATETIME(6) NOT NULL,
  applied_at    DATETIME(6) NULL,
  PRIMARY KEY (dedupe_key),
  KEY idx_terminal_push_ready (status, available_at, lease_until, created_at),
  KEY idx_terminal_push_applied (status, applied_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
