-- Compatible additive migration. Legacy memory content and evidence stay in place.
ALTER TABLE memories ADD COLUMN library_json JSON NULL,
 ADD COLUMN library_version BIGINT UNSIGNED NOT NULL DEFAULT 0;
