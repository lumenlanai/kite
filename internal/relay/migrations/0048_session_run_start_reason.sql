-- Distinguish a first start from a resumed run for operations reporting.
-- Existing rows predate the explicit marker and safely retain "started"; the
-- Platform aggregator also infers repeated historical sessions as resumes.
ALTER TABLE session_runs
  ADD COLUMN start_reason VARCHAR(16) NOT NULL DEFAULT 'started' AFTER session_type;
