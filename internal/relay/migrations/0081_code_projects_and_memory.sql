-- v0.10.5：项目成为一等对象 + 记忆分两层。
--
-- 为什么表名带 code_ 前缀：relay 里 `project` 这个词已经被行动占住了
-- （`action_projects` = 一场行动，`action_plan_nodes.project_id` 指的是它）。
-- 本版说的「项目」是**用户的代码项目**（云鸢 Kite、知更 Robin…），两者同名会让
-- 每一处 join 都要先想一秒「这是哪个 project」——那一秒迟早会想错。
--
-- 分两层是这一版的地基（里程碑 README §记忆分两层）：
--   事实层 = code_projects / code_project_workspaces，操作的确定性副产品，不可关闭；
--   上下文层 = memories，要过一次提炼、可能错，可关闭且默认关。
-- 两层不共表，因为它们的可信度、写入路径与生命周期都不一样。

-- ── 事实层 ──────────────────────────────────────────────────────────────

CREATE TABLE IF NOT EXISTS code_projects (
  id            VARCHAR(64)  NOT NULL,
  owner         VARCHAR(191) NOT NULL,
  display_name  VARCHAR(255) NOT NULL,
  -- 用户平时怎么称呼它（「云鸢」「kite」）。本版只存不用：从原话里提炼别名属上下文层，
  -- 而 remote 解决不了「用户嘴里那个词指哪个东西」——留位给它。
  aliases_json  JSON NOT NULL,
  -- 归一化 remote。NULL = 没托管 git（纯本地目录），此时项目照样成立，只是不自动认亲。
  -- 用 NULL 而不是空串：MySQL 唯一索引不约束 NULL，多个「没有 remote」的项目才能共存。
  fingerprint   VARCHAR(255) NULL,
  created_at    DATETIME(6)  NOT NULL,
  updated_at    DATETIME(6)  NOT NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uk_code_projects_fingerprint (owner, fingerprint),
  KEY idx_code_projects_owner (owner, updated_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS code_project_workspaces (
  owner        VARCHAR(191)  NOT NULL,
  project_id   VARCHAR(64)   NOT NULL,
  machine_id   VARCHAR(191)  NOT NULL,
  path         VARCHAR(4096) NOT NULL,
  -- 路径进不了索引（4096 × utf8mb4 远超 3072 字节上界），主键用它的 sha256。
  path_sha256  CHAR(64)      NOT NULL,
  -- 原样 remote（未归一化）：界面上显示的是用户认得的那一串，不是归一化后的指纹。
  remote       VARCHAR(1024) NOT NULL DEFAULT '',
  last_used_at DATETIME(6)   NULL,
  created_at   DATETIME(6)   NOT NULL,
  PRIMARY KEY (owner, machine_id, path_sha256),
  KEY idx_code_project_ws_project (owner, project_id, last_used_at),
  CONSTRAINT fk_code_project_ws_project
    FOREIGN KEY (project_id) REFERENCES code_projects(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

-- ── 上下文层 ────────────────────────────────────────────────────────────

CREATE TABLE IF NOT EXISTS memories (
  id            VARCHAR(64)  NOT NULL,
  owner         VARCHAR(191) NOT NULL,
  -- alias（称呼）/ pairing（项目与智能体的搭配）/ habit（习惯与偏好）/ portrait（云鸢眼中的你）
  category      VARCHAR(32)  NOT NULL,
  -- 关联的代码项目，可空（习惯与画像是跨项目的）。
  project_id    VARCHAR(64)  NOT NULL DEFAULT '',
  content       TEXT         NOT NULL,
  -- 凭什么这么说：依据的会话 / 行动，界面上要能点回原文。
  -- 一条记忆如果给不出依据，它就不该产出——这是提炼的判据，不是可选字段。
  evidence_json JSON NOT NULL,
  -- 谁写的：kite（云鸢自动，只写事实层）/ session（某次会话经 MCP）/ user（你）/ digest（记忆整理）
  source        VARCHAR(32)  NOT NULL,
  source_ref    VARCHAR(191) NOT NULL DEFAULT '',
  sample_count  INT UNSIGNED NOT NULL DEFAULT 0,
  -- active / disabled。停用是独立于删除的一档：用户往往只是「这次不想要」。
  state         VARCHAR(16)  NOT NULL DEFAULT 'active',
  created_at    DATETIME(6)  NOT NULL,
  updated_at    DATETIME(6)  NOT NULL,
  PRIMARY KEY (id),
  KEY idx_memories_owner_cat (owner, category, state, updated_at),
  KEY idx_memories_owner_project (owner, project_id, state)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS memory_settings (
  owner             VARCHAR(191) NOT NULL,
  -- 上下文层的开关。默认 0 = 关：它要过一次提炼、可能错，得由用户点头才开。
  -- 事实层没有开关，因此这里也没有对应的列。
  context_enabled   TINYINT(1)   NOT NULL DEFAULT 0,
  -- 记忆智能体：跑在用户自己的机器上（架构约束——所有模型调用都走用户订阅，
  -- relay 不持模型凭据）。空 = 还没指定，此时上下文层开着也不会跑。
  agent_machine_id  VARCHAR(191) NOT NULL DEFAULT '',
  agent             VARCHAR(128) NOT NULL DEFAULT '',
  -- daily / idle / manual。默认 manual：不许悄悄烧用户的额度。
  cadence           VARCHAR(16)  NOT NULL DEFAULT 'manual',
  -- 上次跑的实情，界面要如实显示（成本要说清）。
  last_run_at       DATETIME(6)  NULL,
  last_run_status   VARCHAR(32)  NOT NULL DEFAULT '',
  last_run_archives INT UNSIGNED NOT NULL DEFAULT 0,
  last_run_ms       INT UNSIGNED NOT NULL DEFAULT 0,
  revision          BIGINT UNSIGNED NOT NULL DEFAULT 1,
  updated_at        DATETIME(6)  NOT NULL,
  PRIMARY KEY (owner)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

-- ── 归档：为提炼留的三列 ────────────────────────────────────────────────
--
-- digested_at 空 = 还没提炼过；digest_version 是提炼逻辑的版本，规则一升级就 +1，
-- 存量自动重新入队，不必清表。
-- attempts 是失败重试的上界：失败不写 digested_at（下轮自然重来），但一条毒药归档
-- 会被无限重试——delegate_callback_outbox 与审计转发都踩过这个坑，照抄那套隔离。
ALTER TABLE session_archives
  ADD COLUMN digested_at     DATETIME(6) NULL,
  ADD COLUMN digest_version  INT NOT NULL DEFAULT 0,
  ADD COLUMN digest_attempts INT NOT NULL DEFAULT 0;

CREATE INDEX idx_archives_digest
  ON session_archives (account_id, digest_version, digested_at);

-- ── 计划节点：这一步动哪个代码项目 ──────────────────────────────────────
--
-- 生态联调一次动两三个仓，这是跨仓行动的关键：派发时按节点的项目查它在目标机上的路径。
-- 空 = 用行动默认的那个（存量计划一个字不用改，读出来就是「没指定」）。
-- 列名带 code_ 前缀的理由同表名：这张表上的 project_id 已经是行动的了。
ALTER TABLE action_plan_nodes
  ADD COLUMN code_project_id VARCHAR(64) NOT NULL DEFAULT '' AFTER task_kind;
