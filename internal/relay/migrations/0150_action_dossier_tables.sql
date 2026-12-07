-- 牵线 J1：行动档案的六张表（鹿灯 1.4.4.7 §3.2）。全部 CREATE TABLE IF NOT EXISTS，半路退出后可安全重跑。
--
-- agent_task_codenames：代号占用表。主键 (owner, codename_key) 就是「账号内永久唯一」的保证；
--   kind=current 是现用代号，kind=alias 是改名 / 删草稿之后保留 30 天的旧代号（expires_at 到期后可被别的行动占用）。
-- agent_task_docs：档案文件，每次写入一个新版本，旧版本不改不删；finalized_at 非空 = 该版本已定稿锁住。
-- agent_task_refs：外部引用（知更里程碑、鹿灯文档、Git、链接），只存引用不抄原文。
-- agent_task_lanes：成员分路名册。agent_task_todos：行动内部待办。agent_task_log：只追加的运行记录。
CREATE TABLE IF NOT EXISTS agent_task_codenames (
  owner        VARCHAR(191) NOT NULL,
  codename_key VARCHAR(128) NOT NULL,
  task_id      VARCHAR(64)  NOT NULL,
  display      VARCHAR(64)  NOT NULL,
  kind         VARCHAR(8)   NOT NULL,
  expires_at   DATETIME(6)  NULL,
  created_at   DATETIME(6)  NOT NULL,
  PRIMARY KEY (owner, codename_key),
  KEY idx_agent_task_codenames_task (task_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS agent_task_docs (
  task_id      VARCHAR(64)  NOT NULL,
  path         VARCHAR(255) NOT NULL,
  version      INT UNSIGNED NOT NULL,
  owner        VARCHAR(191) NOT NULL,
  kind         VARCHAR(16)  NOT NULL DEFAULT 'other',
  sha256       CHAR(64)     NOT NULL,
  size         INT UNSIGNED NOT NULL,
  content      MEDIUMBLOB   NOT NULL,
  writer_kind  VARCHAR(16)  NOT NULL DEFAULT '',
  writer_id    VARCHAR(191) NOT NULL DEFAULT '',
  finalized_at DATETIME(6)  NULL,
  created_at   DATETIME(6)  NOT NULL,
  PRIMARY KEY (task_id, path, version),
  KEY idx_agent_task_docs_owner (owner, task_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS agent_task_refs (
  task_id    VARCHAR(64)  NOT NULL,
  kind       VARCHAR(24)  NOT NULL,
  ref        VARCHAR(255) NOT NULL,
  owner      VARCHAR(191) NOT NULL,
  label      VARCHAR(200) NOT NULL DEFAULT '',
  pin        VARCHAR(64)  NOT NULL DEFAULT '',
  created_at DATETIME(6)  NOT NULL,
  PRIMARY KEY (task_id, kind, ref),
  KEY idx_agent_task_refs_owner (owner)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS agent_task_lanes (
  task_id         VARCHAR(64)  NOT NULL,
  lane_key        VARCHAR(64)  NOT NULL,
  owner           VARCHAR(191) NOT NULL,
  title           VARCHAR(200) NOT NULL DEFAULT '',
  agent           VARCHAR(64)  NOT NULL DEFAULT '',
  model           VARCHAR(80)  NOT NULL DEFAULT '',
  effort          VARCHAR(40)  NOT NULL DEFAULT '',
  brief_doc       VARCHAR(255) NOT NULL DEFAULT '',
  report_doc      VARCHAR(255) NOT NULL DEFAULT '',
  status          VARCHAR(16)  NOT NULL DEFAULT 'planned',
  session_id      VARCHAR(160) NOT NULL DEFAULT '',
  history_json    TEXT         NULL,
  sort_order      INT          NOT NULL DEFAULT 0,
  updated_at      DATETIME(6)  NOT NULL,
  PRIMARY KEY (task_id, lane_key),
  KEY idx_agent_task_lanes_owner (owner),
  KEY idx_agent_task_lanes_session (session_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS agent_task_todos (
  id          BIGINT       NOT NULL AUTO_INCREMENT,
  task_id     VARCHAR(64)  NOT NULL,
  owner       VARCHAR(191) NOT NULL,
  body        VARCHAR(2000) NOT NULL,
  who         VARCHAR(8)   NOT NULL,
  state       VARCHAR(8)   NOT NULL DEFAULT 'open',
  lane_key    VARCHAR(64)  NOT NULL DEFAULT '',
  decision_id VARCHAR(160) NOT NULL DEFAULT '',
  refs_json   TEXT         NULL,
  created_at  DATETIME(6)  NOT NULL,
  updated_at  DATETIME(6)  NOT NULL,
  PRIMARY KEY (id),
  KEY idx_agent_task_todos_task (task_id, state)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS agent_task_log (
  id         BIGINT       NOT NULL AUTO_INCREMENT,
  task_id    VARCHAR(64)  NOT NULL,
  owner      VARCHAR(191) NOT NULL,
  kind       VARCHAR(16)  NOT NULL,
  body       VARCHAR(8000) NOT NULL,
  writer     VARCHAR(191) NOT NULL DEFAULT '',
  refs_json  TEXT         NULL,
  at         DATETIME(6)  NOT NULL,
  PRIMARY KEY (id),
  KEY idx_agent_task_log_task (task_id, id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
