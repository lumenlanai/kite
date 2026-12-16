-- Startup executes and inspects these steps individually via closureDDLPlan.
ALTER TABLE mcp_services ADD COLUMN addon_install_id CHAR(29) NULL, ALGORITHM=INSTANT;
ALTER TABLE mcp_services ADD KEY ix_mcp_service_addon (addon_install_id), ALGORITHM=INPLACE, LOCK=NONE;
ALTER TABLE skills ADD COLUMN addon_install_id CHAR(29) NULL, ALGORITHM=INSTANT;
ALTER TABLE skills ADD KEY ix_skill_addon (addon_install_id), ALGORITHM=INPLACE, LOCK=NONE;
ALTER TABLE ops_calls ADD COLUMN addon_version VARCHAR(64) NULL, ALGORITHM=INSTANT;
