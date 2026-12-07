CREATE TABLE IF NOT EXISTS mcp_services (
  id VARCHAR(64) NOT NULL,
  scope ENUM('user','team','org') NOT NULL,
  scope_id VARCHAR(255) NOT NULL,
  name VARCHAR(16) NOT NULL,
  display_name VARCHAR(255) NOT NULL,
  endpoint TEXT NOT NULL,
  auth_kind ENUM('none','token','oauth') NOT NULL,
  auth_json JSON NOT NULL,
  client_secret_ct BLOB NULL,
  state ENUM('enabled','disabled') NOT NULL,
  catalog_at_ms BIGINT NOT NULL DEFAULT 0,
  catalog_needs_binding BOOLEAN NOT NULL DEFAULT FALSE,
  created_by VARCHAR(255) NOT NULL,
  created_at_ms BIGINT NOT NULL,
  updated_at_ms BIGINT NOT NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uq_mcp_service_scope_name (scope,scope_id,name)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS mcp_service_tools (
  service_id VARCHAR(64) NOT NULL,
  tool_name VARBINARY(512) NOT NULL,
  exposed_name VARCHAR(48) NOT NULL,
  title VARCHAR(255) NOT NULL,
  description TEXT NOT NULL,
  input_schema JSON NOT NULL,
  read_only BOOLEAN NOT NULL,
  access ENUM('open','grant','blocked') NOT NULL,
  PRIMARY KEY (service_id,tool_name),
  UNIQUE KEY uq_mcp_tool_exposed_name (service_id,exposed_name),
  CONSTRAINT fk_mcp_catalog_service FOREIGN KEY (service_id) REFERENCES mcp_services(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS mcp_bindings (
  service_id VARCHAR(64) NOT NULL,
  member VARCHAR(255) NOT NULL,
  state ENUM('pending','authorized','expired','revoked') NOT NULL,
  secret_ct BLOB NULL,
  expires_at_ms BIGINT NULL,
  revoked_by VARCHAR(255) NOT NULL DEFAULT '',
  revoked_at_ms BIGINT NOT NULL DEFAULT 0,
  created_at_ms BIGINT NOT NULL,
  updated_at_ms BIGINT NOT NULL,
  PRIMARY KEY (service_id,member),
  KEY ix_mcp_binding_member (member),
  CONSTRAINT fk_mcp_binding_service FOREIGN KEY (service_id) REFERENCES mcp_services(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS mcp_oauth_flows (
  state VARCHAR(64) NOT NULL,
  service_id VARCHAR(64) NOT NULL,
  member VARCHAR(255) NOT NULL,
  verifier_ct BLOB NOT NULL,
  expires_at_ms BIGINT NOT NULL,
  PRIMARY KEY (state),
  UNIQUE KEY uq_mcp_oauth_service_member (service_id,member),
  KEY ix_mcp_oauth_member (member),
  CONSTRAINT fk_mcp_oauth_service FOREIGN KEY (service_id) REFERENCES mcp_services(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS skills (
  id VARCHAR(64) NOT NULL,
  scope ENUM('user','team','org') NOT NULL,
  scope_id VARCHAR(255) NOT NULL,
  name VARCHAR(64) NOT NULL,
  title VARCHAR(255) NOT NULL,
  summary TEXT NOT NULL,
  body MEDIUMTEXT NOT NULL,
  tool_refs JSON NOT NULL,
  state ENUM('enabled','disabled') NOT NULL,
  version INT UNSIGNED NOT NULL,
  created_by VARCHAR(255) NOT NULL,
  updated_by VARCHAR(255) NOT NULL,
  created_at_ms BIGINT NOT NULL,
  updated_at_ms BIGINT NOT NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uq_skill_scope_name (scope,scope_id,name)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
