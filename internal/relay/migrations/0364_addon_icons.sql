CREATE TABLE IF NOT EXISTS addon_icons (
  sha256 CHAR(64) NOT NULL,
  content_type VARCHAR(32) NOT NULL,
  body MEDIUMBLOB NOT NULL,
  signed TINYINT NOT NULL,
  seen_at_ms BIGINT NOT NULL,
  PRIMARY KEY (sha256),
  KEY ix_addon_icon_sweep (signed, seen_at_ms)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
