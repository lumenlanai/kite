ALTER TABLE work_orders
  ADD COLUMN result_contract TEXT NULL AFTER result_schema,
  ADD COLUMN result_required BOOLEAN NOT NULL DEFAULT FALSE AFTER result_contract;
