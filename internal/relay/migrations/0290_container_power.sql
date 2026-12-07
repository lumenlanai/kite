ALTER TABLE dsh_containers
  ADD COLUMN name_custom TINYINT(1) NOT NULL DEFAULT 0,
  ADD COLUMN restarting TINYINT(1) NOT NULL DEFAULT 0;

-- Rollback keeps both columns; older releases do not read them.
