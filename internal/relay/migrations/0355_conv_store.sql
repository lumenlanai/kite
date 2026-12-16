CREATE TABLE IF NOT EXISTS conv_streams (
 session_id VARCHAR(191) NOT NULL PRIMARY KEY, owner VARCHAR(191) NOT NULL, machine_id VARCHAR(191) NOT NULL,
 vendor VARCHAR(64) NOT NULL DEFAULT '', state VARCHAR(16) NOT NULL, gen INT NOT NULL DEFAULT 0,
 through_seq BIGINT NOT NULL DEFAULT 0, max_seq BIGINT NOT NULL DEFAULT 0,
 cursor_json JSON NULL, support_json JSON NULL,
 meta_json JSON NULL,            -- 标题、工作目录、计数、起止、结局、complete
 nav_total BIGINT NOT NULL DEFAULT 0, archived_through BIGINT NOT NULL DEFAULT 0, pruned_through BIGINT NOT NULL DEFAULT 0,
 next_part_no INT NOT NULL DEFAULT 0,
 conn_gen BIGINT NOT NULL DEFAULT 0,  -- 最近一次打开本流的 daemon 连接代次（跨 relay 重启单调），供无能力位连接在闸门外按代次切旧路径
 ended_at DATETIME(6) NULL, updated_at DATETIME(6) NOT NULL,
 KEY conv_streams_due (state, ended_at), KEY conv_streams_owner (owner, updated_at), KEY conv_streams_machine (machine_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE TABLE IF NOT EXISTS conv_items (
 session_id VARCHAR(191) NOT NULL, seq BIGINT NOT NULL, gen INT NOT NULL, id_hash CHAR(64) NOT NULL,
 ver BIGINT NOT NULL, kind VARCHAR(16) NOT NULL, src_file SMALLINT NOT NULL, src_pos BIGINT NOT NULL,
 nav_off BIGINT NOT NULL DEFAULT 0, nav_json JSON NULL,   -- 只有 user 行有：ConvIndexEntry 的 head/cut/att/atts（G22）
 body_hash CHAR(64) NOT NULL, body MEDIUMBLOB NOT NULL,   -- gzip(ConvItem JSON)
 PRIMARY KEY (session_id, seq), UNIQUE KEY conv_items_id (session_id, gen, id_hash),
 KEY conv_items_kind (session_id, kind, seq), KEY conv_items_src (session_id, src_file, src_pos)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE TABLE IF NOT EXISTS conv_hides (
 session_id VARCHAR(191) NOT NULL, from_seq BIGINT NOT NULL, to_seq BIGINT NOT NULL, gen INT NOT NULL,
 created_at DATETIME(6) NOT NULL, PRIMARY KEY (session_id, from_seq, to_seq)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE TABLE IF NOT EXISTS conv_blobs (
 session_id VARCHAR(191) NOT NULL, blob_id CHAR(64) NOT NULL, bytes BIGINT NOT NULL, created_at DATETIME(6) NOT NULL,
 state VARCHAR(16) NOT NULL DEFAULT 'ready', reserved_at DATETIME(6) NULL, writer_id VARCHAR(64) NOT NULL DEFAULT '',
 PRIMARY KEY (session_id, blob_id), KEY conv_blobs_reserved (state, reserved_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
CREATE TABLE IF NOT EXISTS conv_paths (          -- 条目引用过的文件路径，供 conv_file_tool 判断「对话里出现过」
 session_id VARCHAR(191) NOT NULL, path_hash CHAR(64) NOT NULL, PRIMARY KEY (session_id, path_hash)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
