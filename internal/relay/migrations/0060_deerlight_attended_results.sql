-- M5: retain the exact normalized DeerlightTaskResult that arrived through the
-- session-bound WorkReport channel. Existing generic reports keep this column NULL.
ALTER TABLE action_work_reports
    ADD COLUMN result_json JSON NULL AFTER summary;
