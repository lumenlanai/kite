-- The application a person chose for a file extension.
CREATE TABLE IF NOT EXISTS addon_file_handler_prefs (
  owner          VARCHAR(191) NOT NULL,
  ext            VARCHAR(16) NOT NULL,
  install_id     VARCHAR(64) NOT NULL,
  updated_at_ms  BIGINT NOT NULL,
  PRIMARY KEY (owner, ext),
  KEY ix_addon_file_handler_pref_install (install_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
