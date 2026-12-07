CREATE TABLE view_reviews (
  view_id VARCHAR(40) PRIMARY KEY, owner VARCHAR(64) NOT NULL,
  state VARCHAR(16) NOT NULL, round INT NOT NULL DEFAULT 0, shown_revision INT UNSIGNED NOT NULL DEFAULT 0,
  spec_json TEXT NOT NULL, item_count INT NOT NULL DEFAULT 1, planned INT NOT NULL DEFAULT 0,
  attempt_round INT NOT NULL DEFAULT 0, attempt_state VARCHAR(12) NOT NULL DEFAULT '', attempt_code VARCHAR(48) NOT NULL DEFAULT '',
  attempt_done INT NOT NULL DEFAULT 0, attempt_started_at DATETIME(6) NULL, capture_idem VARCHAR(64) NOT NULL DEFAULT '',
  update_offered TINYINT(1) NOT NULL DEFAULT 0, captured_at DATETIME(6) NULL, notified_at DATETIME(6) NULL,
  draft_json MEDIUMTEXT NULL, draft_version BIGINT NOT NULL DEFAULT 0, draft_updated_at DATETIME(6) NULL,
  feedback_json MEDIUMTEXT NULL, verdict VARCHAR(16) NOT NULL DEFAULT '', submit_idem VARCHAR(64) NULL,
  submitted_at DATETIME(6) NULL, submitted_via VARCHAR(8) NOT NULL DEFAULT '',
  delivery_attempts INT NOT NULL DEFAULT 0, delivery_next_at DATETIME(6) NULL, undeliverable VARCHAR(24) NOT NULL DEFAULT '',
  purge_after DATETIME(6) NULL, images_purged TINYINT(1) NOT NULL DEFAULT 0,
  created_at DATETIME(6) NOT NULL, updated_at DATETIME(6) NOT NULL,
  UNIQUE KEY uq_view_reviews_submit (view_id, submit_idem),
  KEY idx_view_reviews_owner (owner, updated_at), KEY idx_view_reviews_purge (purge_after),
  KEY idx_view_reviews_delivery (delivery_next_at)
);
CREATE TABLE view_review_shots (
  id VARCHAR(40) PRIMARY KEY, view_id VARCHAR(40) NOT NULL, owner VARCHAR(64) NOT NULL, round INT NOT NULL,
  items_json VARCHAR(64) NOT NULL, path VARCHAR(512) NOT NULL, viewport VARCHAR(8) NOT NULL,
  state VARCHAR(8) NOT NULL, code VARCHAR(48) NOT NULL DEFAULT '', http_status INT NOT NULL DEFAULT 0,
  redirected_to VARCHAR(512) NOT NULL DEFAULT '', width INT NOT NULL DEFAULT 0, height INT NOT NULL DEFAULT 0,
  dpr DECIMAL(3,1) NOT NULL DEFAULT 1, css_width INT NOT NULL DEFAULT 0, truncated TINYINT(1) NOT NULL DEFAULT 0,
  object_key VARCHAR(255) NOT NULL DEFAULT '', thumb_key VARCHAR(255) NOT NULL DEFAULT '',
  mime VARCHAR(24) NOT NULL DEFAULT '', size_bytes BIGINT NOT NULL DEFAULT 0, sha256 CHAR(64) NOT NULL DEFAULT '',
  captured_at DATETIME(6) NOT NULL,
  UNIQUE KEY uq_view_review_shots (view_id, round, path(191), viewport), KEY idx_view_review_shots_owner (owner)
);
CREATE TABLE view_review_images (
  id VARCHAR(40) PRIMARY KEY, view_id VARCHAR(40) NOT NULL, owner VARCHAR(64) NOT NULL,
  sha256 CHAR(64) NOT NULL, size_bytes BIGINT NOT NULL, mime VARCHAR(24) NOT NULL,
  object_key VARCHAR(255) NOT NULL, state VARCHAR(12) NOT NULL, -- minted | uploaded | attached
  upload_expires_at DATETIME(6) NOT NULL, created_at DATETIME(6) NOT NULL,
  UNIQUE KEY uq_view_review_images (view_id, sha256), KEY idx_view_review_images_owner (owner)
);

-- Rollback: additive tables remain. Before rollback to v0.34.0, disable KITE_RELAY_SHOT_URL and run a sweep; otherwise purge via the existing storage inventory ledger (present=1). Never drop rows while objects are present.
