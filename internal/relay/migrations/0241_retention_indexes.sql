-- Additive and compatible with pre-0241 writers: the time stays in body.
-- Do not STR_TO_DATE RFC3339Nano in SQL: legacy values may carry offsets.
-- The indexed date prefix only selects candidates. Go verifies the full UTC
-- instant and protects the immutable payload again in the bounded DELETE.
ALTER TABLE model_stop_observations
  ADD COLUMN retention_day VARCHAR(10)
    GENERATED ALWAYS AS (LEFT(JSON_UNQUOTE(JSON_EXTRACT(body,'$.view.at')),10)) VIRTUAL,
  ADD INDEX idx_model_stop_retention (retention_day);
CREATE INDEX idx_storage_maintenance_retention ON storage_maintenance_runs(finished_at);
CREATE INDEX idx_device_attention_retention ON device_attention_notices(noticed_at);
