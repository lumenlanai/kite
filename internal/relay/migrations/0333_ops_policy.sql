ALTER TABLE mcp_services
    ADD COLUMN read_mode ENUM('direct','off') NOT NULL DEFAULT 'direct',
    ADD COLUMN cost_mode ENUM('ask','off') NOT NULL DEFAULT 'ask',
    ADD COLUMN delete_mode ENUM('ask','off') NOT NULL DEFAULT 'ask',
    ADD COLUMN unrated_mode ENUM('ask','off') NOT NULL DEFAULT 'ask';
