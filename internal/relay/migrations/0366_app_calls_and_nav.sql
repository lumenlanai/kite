ALTER TABLE ops_calls MODIFY COLUMN via ENUM('session','web','external','team_member','internal','app') NOT NULL;
ALTER TABLE ops_calls ADD COLUMN app_install_id VARCHAR(64) NOT NULL DEFAULT '';
ALTER TABLE ops_calls ADD INDEX ix_ops_call_app (app_install_id, status, expires_at_ms);
ALTER TABLE account_ui_prefs ADD COLUMN app_nav JSON NULL;
