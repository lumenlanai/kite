CREATE TABLE IF NOT EXISTS kite_group_files (
  group_id VARCHAR(40) NOT NULL,
  path VARCHAR(120) COLLATE utf8mb4_bin NOT NULL,
  version INT NOT NULL,
  owner VARCHAR(128) NOT NULL,
  sha256 CHAR(64) CHARACTER SET ascii NOT NULL,
  size BIGINT NOT NULL,
  object_key VARCHAR(512) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  writer_kind VARCHAR(16) NOT NULL,
  writer_id VARCHAR(160) NOT NULL DEFAULT '',
  created_at DATETIME(3) NOT NULL,
  PRIMARY KEY (group_id, path, version),
  KEY file_created (group_id, created_at),
  KEY file_owner_key (owner, object_key)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE TABLE IF NOT EXISTS kite_project_plans (
  plan_id VARCHAR(40) NOT NULL,
  version INT NOT NULL,
  owner VARCHAR(128) NOT NULL,
  project VARCHAR(80) NOT NULL,
  project_key VARCHAR(512) COLLATE utf8mb4_bin NOT NULL,
  title VARCHAR(120) NOT NULL,
  sha256 CHAR(64) CHARACTER SET ascii NOT NULL,
  size BIGINT NOT NULL,
  object_key VARCHAR(512) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  source_kind VARCHAR(16) NOT NULL,
  source_ref VARCHAR(160) NOT NULL DEFAULT '',
  created_at DATETIME(3) NOT NULL,
  PRIMARY KEY (plan_id, version),
  KEY owner_project_created (owner, project_key, created_at),
  KEY plan_owner_key (owner, object_key)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
