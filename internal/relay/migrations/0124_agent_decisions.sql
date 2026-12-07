-- v0.14.7：持久待决项（鹿灯 1.30.4 F13）。
--
-- 智能体经 request_review 问用户的事，此前只挂在 relay 内存里，发问方同步等待到点就撤掉：
-- MCP 客户端单次调用约 11 分钟就被掐断，之后用户的答复找不到人。现在发起即落库，一直挂在用户的
-- 待决队列里，直到用户答复、发问方 / 用户本人撤回，或到了发问时给的期限。
--
-- status：pending / answered / expired / withdrawn。expired 与 withdrawn 都**不是拒绝**——
-- 拒绝是用户的一种答复，落在 answered。只认第一个答复：结束态只能从 pending 迁出（CAS）。
--
-- id 就是评审请求的 reqId（daemon 生成的 dc_… 或远程凭据的 av_…），全局唯一。
-- asker_credential 非空 = 远程智能体凭据发起（会话内智能体发起时为空，用 session_id 认人）。
CREATE TABLE IF NOT EXISTS agent_decisions (
  id                VARCHAR(160) NOT NULL,
  owner             VARCHAR(191) NOT NULL,
  machine_id        VARCHAR(160) NOT NULL DEFAULT '',
  session_id        VARCHAR(160) NOT NULL DEFAULT '',
  asker_credential  VARCHAR(160) NOT NULL DEFAULT '',
  asker_name        VARCHAR(191) NOT NULL DEFAULT '',
  question          TEXT         NOT NULL,
  context_text      MEDIUMTEXT   NULL,
  options_json      JSON         NULL,
  persistent        TINYINT(1)   NOT NULL DEFAULT 1,
  status            VARCHAR(16)  NOT NULL,
  answer            MEDIUMTEXT   NULL,
  resolved_by       VARCHAR(32)  NOT NULL DEFAULT '',
  resolved_via      VARCHAR(32)  NOT NULL DEFAULT '',
  created_at        DATETIME(6)  NOT NULL,
  expires_at        DATETIME(6)  NULL,
  resolved_at       DATETIME(6)  NULL,
  delivered_via     VARCHAR(16)  NOT NULL DEFAULT '',
  delivered_at      DATETIME(6)  NULL,
  PRIMARY KEY (id),
  KEY idx_agent_decisions_owner_status (owner, status, created_at),
  KEY idx_agent_decisions_pending_expiry (status, expires_at),
  KEY idx_agent_decisions_session (owner, session_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
