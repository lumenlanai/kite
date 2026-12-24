CREATE TABLE IF NOT EXISTS addon_ui_views (
  sha256 CHAR(64) NOT NULL,
  body MEDIUMBLOB NOT NULL,
  bytes INT NOT NULL,
  seen_at_ms BIGINT NOT NULL,
  PRIMARY KEY (sha256),
  KEY ix_addon_ui_view_sweep (seen_at_ms)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS addon_app_state (
  owner VARCHAR(191) NOT NULL,
  install_id VARCHAR(64) NOT NULL,
  view VARCHAR(32) NOT NULL,
  body JSON NOT NULL,
  bytes INT NOT NULL,
  updated_at_ms BIGINT NOT NULL,
  PRIMARY KEY (owner, install_id, view),
  KEY ix_addon_app_state_install (install_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

ALTER TABLE addon_installs ADD COLUMN app_views_json JSON NULL;
