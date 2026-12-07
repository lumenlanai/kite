CREATE TABLE IF NOT EXISTS mcp_limit_settings (
  id TINYINT UNSIGNED NOT NULL,
  max_user_services INT UNSIGNED NOT NULL DEFAULT 0,
  binding_calls_per_min INT UNSIGNED NOT NULL DEFAULT 0,
  user_calls_per_min INT UNSIGNED NOT NULL DEFAULT 0,
  user_calls_per_day INT UNSIGNED NOT NULL DEFAULT 0,
  version BIGINT NOT NULL,
  updated_by VARCHAR(255) NOT NULL,
  updated_at_ms BIGINT NOT NULL,
  PRIMARY KEY (id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
