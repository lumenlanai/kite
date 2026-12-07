-- 申请改达成条件（行动概览 W4，设计 KITE-DOSSIER-USER-TODOS §3 / §4.3）。
--
-- 申请放独立表，不进 agent_decisions：回滚到旧镜像时，旧镜像里读写提问表的调用点都没有 kind 条件，
-- 混进去会把申请当成「智能体的提问」。ID 前缀 cc_，「等你决定」门面按前缀分派（与待看记录 vw_ 同一做法）。
--
-- criteria_rev_at：申请那一刻的条件集修订号（agent_task_overview_meta.criteria_rev）。同意时若已变（期间用户亲手改过条件），
--   申请转为 outcome=stale、一条都不应用。
-- status 词表与提问表一致：pending / answered / expired / withdrawn；answered 时 outcome 是 applied / rejected / stale。
-- proposer_session / proposer_credential：谁提的——主持会话，或用户的远程智能体凭据（二选一；凭据按账号级处理，不受机器范围约束，因为每次改动都要用户本人确认）。
-- changes_json：[{op, id, title?, detail?, sortOrder?, fromTitle?, fromDetail?, fromSortOrder?}]，同意时整批应用。
CREATE TABLE IF NOT EXISTS agent_criteria_proposals (
  id               VARCHAR(40)  NOT NULL,
  owner            VARCHAR(191) NOT NULL,
  task_id          VARCHAR(64)  NOT NULL,
  proposer_session VARCHAR(64)  NOT NULL DEFAULT '',
  proposer_credential VARCHAR(80) NOT NULL DEFAULT '',
  proposer_name    VARCHAR(80)  NOT NULL DEFAULT '',
  machine_id       VARCHAR(64)  NOT NULL DEFAULT '',
  reason           TEXT         NOT NULL,
  changes_json     MEDIUMTEXT   NOT NULL,
  criteria_rev_at  BIGINT UNSIGNED NOT NULL DEFAULT 0,
  status           VARCHAR(12)  NOT NULL DEFAULT 'pending',
  outcome          VARCHAR(12)  NOT NULL DEFAULT '',
  answer           TEXT         NULL,
  created_at       DATETIME(3)  NOT NULL,
  expires_at       DATETIME(3)  NOT NULL,
  resolved_at      DATETIME(3)  NULL,
  resolved_by      VARCHAR(12)  NOT NULL DEFAULT '',
  resolved_via     VARCHAR(12)  NOT NULL DEFAULT '',
  PRIMARY KEY (id),
  KEY idx_agent_criteria_proposals_owner (owner, status, created_at),
  KEY idx_agent_criteria_proposals_task (task_id, status),
  KEY idx_agent_criteria_proposals_due (status, expires_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
