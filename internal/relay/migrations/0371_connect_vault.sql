-- Account connections (v0.52): the built-in vault and self-registered apps.
-- Two new tables, so a half-applied run continues and older relays ignore them.
CREATE TABLE IF NOT EXISTS vault_items (
  id CHAR(29) NOT NULL,
  scope ENUM('member','deploy','install') NOT NULL,
  scope_id VARCHAR(255) NOT NULL,
  kind ENUM('secret','grant','app') NOT NULL,
  subject VARCHAR(255) NULL,
  name VARCHAR(255) NOT NULL DEFAULT '',
  type_key VARCHAR(128) NOT NULL DEFAULT '',
  labels_json TEXT NULL,
  generation BIGINT NOT NULL,
  ciphertext BLOB NOT NULL,
  expires_at_ms BIGINT NULL,
  created_at_ms BIGINT NOT NULL,
  updated_at_ms BIGINT NOT NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uq_vault_item_subject (scope,scope_id,kind,subject),
  KEY ix_vault_item_type (scope,scope_id,type_key),
  KEY ix_vault_item_kind (kind,subject)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS oauth_client_apps (
  id CHAR(29) NOT NULL,
  audience VARCHAR(64) NOT NULL,
  issuer VARCHAR(255) NOT NULL,
  client_id VARCHAR(255) NOT NULL,
  secret_ref VARCHAR(128) NOT NULL DEFAULT '',
  token_endpoint TEXT NOT NULL,
  revocation_endpoint TEXT NULL,
  install_url TEXT NULL,
  generation BIGINT NOT NULL,
  updated_by VARCHAR(255) NOT NULL,
  created_at_ms BIGINT NOT NULL,
  updated_at_ms BIGINT NOT NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uq_oauth_client_app (audience,issuer)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
