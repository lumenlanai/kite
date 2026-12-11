ALTER TABLE mcp_service_tools
  ADD COLUMN risk ENUM('read','write','cost','delete') NULL,
  ADD COLUMN write_mode ENUM('direct','ask') NULL;

ALTER TABLE mcp_services
  ADD COLUMN catalog_id VARCHAR(32) NULL,
  ADD COLUMN write_mode ENUM('direct','ask','off') NOT NULL DEFAULT 'direct',
  ADD KEY ix_mcp_service_catalog (scope, scope_id, catalog_id);
