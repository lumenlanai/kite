-- Agent HTTP MCP request IDs use ar_ + 32 random bytes as hex (67 characters).
-- Preserve existing data, the empty default and the complete request lookup index.
-- utf8mb4 VARCHAR(191) needs at most 764 index bytes, within InnoDB limits.
-- Repeating MODIFY after DDL commit but before ledger commit is safe.
ALTER TABLE delegated_task MODIFY COLUMN req_id VARCHAR(191) NOT NULL DEFAULT '';
