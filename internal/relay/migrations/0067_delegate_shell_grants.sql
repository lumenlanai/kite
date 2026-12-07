CREATE TABLE IF NOT EXISTS delegate_shell_grants (
  owner         VARCHAR(191) NOT NULL,
  app_id        VARCHAR(64)  NOT NULL,
  revoked       TINYINT(1)   NOT NULL DEFAULT 0,
  expires_at    DATETIME(6)  NULL,
  step_up_until DATETIME(6)  NULL,
  created_at    DATETIME(6)  NOT NULL,
  updated_at    DATETIME(6)  NOT NULL,
  PRIMARY KEY (owner, app_id),
  KEY idx_delegate_shell_expiry (expires_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
