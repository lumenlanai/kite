CREATE TABLE IF NOT EXISTS conv_archive_parts (
 session_id VARCHAR(191) NOT NULL, part_no INT NOT NULL, from_seq BIGINT NOT NULL, to_seq BIGINT NOT NULL,
 object_key VARCHAR(1024) NOT NULL, index_key VARCHAR(1024) NOT NULL, items INT NOT NULL, bytes BIGINT NOT NULL,
 created_at DATETIME(6) NOT NULL, PRIMARY KEY (session_id, part_no), KEY conv_parts_to (session_id, to_seq)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
