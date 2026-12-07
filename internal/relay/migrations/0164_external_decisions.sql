-- 汇流 MK · X1：外部待决（生态产品里「等本人决定」的事项镜像成云鸢的决策卡，ID 前缀 xd_）。纯加法：两张新表。
--
-- external_decisions：一张卡一行，(owner, product, ref) 终身唯一。状态与轮次以产品为准，云鸢只是镜像与答复入口。
--   idem_digest：内容摘要，只算卡型、规范化后的 payload 与排序后的 actions，不含 round / version / expiresAt。
--   status：pending / resolving / approved / rejected / expired / withdrawn。
--   round：产品自己的「第几次请本人确认」，云鸢只存只比较、从不自增。product_version：产品对这条请求每次变更的单调版本。
--   resolve_nonce / resolving_since：本人点了回写动作、回写还没落定时的标记，扫描按 resolving_since 超时退回 pending。
--   outcome_action / resolved_by / resolved_via：结局是哪个动作、谁落定的（user / product / relay）、经哪条路（writeback / close / deadline）。
--   writeback_*：最近一次回写的结果，给网页与产品纠偏看。
--   重开（产品给更大的 round）时清掉 resolve_* / resolved_* / outcome_action / writeback_*。
-- external_decision_events：只追加的事件，jti 只存编号、不存票。
-- 独立表、独立前缀，不进 agent_decisions：回滚到旧镜像时旧代码不读这两张表，不会把外部卡当成智能体的提问。
CREATE TABLE IF NOT EXISTS external_decisions (
  id                 VARCHAR(40)  NOT NULL,
  owner              VARCHAR(191) NOT NULL,
  product            VARCHAR(32)  NOT NULL,
  template           VARCHAR(64)  NOT NULL,
  ref                VARCHAR(128) NOT NULL,
  idem_digest        CHAR(64)     NOT NULL,
  payload_json       MEDIUMTEXT   NULL,
  actions_json       TEXT         NOT NULL,
  status             VARCHAR(16)  NOT NULL,
  round              INT          NOT NULL,
  product_version    BIGINT       NOT NULL,
  resolve_nonce      CHAR(26)     NULL,
  resolving_since    DATETIME(3)  NULL,
  outcome_action     VARCHAR(32)  NULL,
  resolved_by        VARCHAR(16)  NULL,
  resolved_via       VARCHAR(16)  NULL,
  writeback_state    VARCHAR(16)  NULL,
  writeback_code     VARCHAR(48)  NULL,
  writeback_attempts INT          NOT NULL DEFAULT 0,
  writeback_last_at  DATETIME(3)  NULL,
  created_at         DATETIME(3)  NOT NULL,
  updated_at         DATETIME(3)  NOT NULL,
  expires_at         DATETIME(3)  NOT NULL,
  resolved_at        DATETIME(3)  NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uk_xd_ref (owner, product, ref),
  KEY idx_xd_owner_status (owner, status, created_at),
  KEY idx_xd_due (status, expires_at),
  KEY idx_xd_resolving (status, resolving_since),
  KEY idx_xd_resolved (status, resolved_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS external_decision_events (
  id           BIGINT       NOT NULL AUTO_INCREMENT,
  decision_id  VARCHAR(40)  NOT NULL,
  owner        VARCHAR(191) NOT NULL,
  kind         VARCHAR(24)  NOT NULL,
  actor        VARCHAR(16)  NOT NULL,
  action       VARCHAR(32)  NULL,
  round        INT          NOT NULL,
  version      BIGINT       NOT NULL,
  jti          VARCHAR(64)  NULL,
  code         VARCHAR(48)  NULL,
  at           DATETIME(3)  NOT NULL,
  PRIMARY KEY (id),
  KEY idx_xde_decision (decision_id, at),
  KEY idx_xde_owner (owner, at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
