-- 行动的「最多同时几路」与「需要你决定的操作」（牵线 v0.21.0 L 路）。
--
-- agent_task_concurrency：每条行动一个同时在跑的成员上限（1–20）。没有这一行 = 默认 10。
--   数字只属于行动，不再挂在授权票上；「在跑」每次现算，不存计数。
--   存量票的 max_members 不在迁移里改数据（保持纯加法、可安全退回）：读上限时这一行不存在、行动却有旧票，
--   就取 LEAST(GREATEST(旧票 max_members, 10), 20) 作为初始上限（见 actionGrantStore.limitOf），用户第一次改上限才落这一行。
-- action_member_reservations：行动里「正在启动 / 正在恢复」的成员占位（带租约），库里的权威状态。
--   「占着名额」= 这条行动里 running 的成员会话（sessions 表）∪ state=starting 且会话还没在跑的占位，判定在 MySQL 命名锁内
--   只读数据库。占位到期不等于「没起来」：state 只由「会话真的起来了（consumed）」、「起失败被释放（released）」、
--   「到期后 daemon 明确回了 session_not_found，或 daemon 权威离线（超过重连宽限）→ fenced」改变；
--   在线但没回执、路由失败、普通 kill_failed 都继续占位并重试。attempt 是租约代次：取消 / 确认 / 释放 / 围栏都带它做 CAS，
--   旧回执、旧扫描动不了新一轮。tombstone=1（围栏过）的行永不按时间清理（daemon outbox 的投递没有过期），之后迟到的
--   session.started 一律拒绝；每个会话号只有一行，存储量以会话号封顶。dispatch_json 是占位时的派发归属（行动 / 角色 / 派发者 / 目的…），
--   relay 重启后 started 才到时据此恢复完整归属，先让「归属正确的 running」入库再消费占位。
--   next_check_at 是下一次对账时间：对账过一次、结果仍不确定（继续占位）的行被排到后面，按它轮转，前排长期不确定的行不会永久占住扫描队首。
--   relay 按单实例设计（见 scripts/check_relay_topology.py 的拓扑门）：多副本须先改这里。
-- action_approvals：智能体想做、但必须由用户本人点头才执行的操作（目前两种：在这条行动里起一个成员、调高同时路数）。
--   decision_id 就是「等你决定」里的那条待决项号；执行结果写回 outcome_json，执行只认第一次（待决项的 CAS）。
CREATE TABLE IF NOT EXISTS agent_task_concurrency (
 task_id VARCHAR(64) NOT NULL,
 owner VARCHAR(191) NOT NULL,
 max_concurrent INT NOT NULL,
 updated_by VARCHAR(191) NOT NULL DEFAULT '',
 updated_at DATETIME(6) NOT NULL,
 PRIMARY KEY (task_id),
 KEY idx_agent_task_concurrency_owner (owner)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS action_approvals (
 decision_id VARCHAR(64) NOT NULL,
 owner VARCHAR(191) NOT NULL,
 task_id VARCHAR(64) NOT NULL,
 kind VARCHAR(32) NOT NULL,
 payload_json JSON NOT NULL,
 outcome_json JSON NULL,
 created_at DATETIME(6) NOT NULL,
 settled_at DATETIME(6) NULL,
 PRIMARY KEY (decision_id),
 KEY idx_action_approvals_owner_task (owner, task_id),
 KEY idx_action_approvals_unsettled (settled_at, created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS action_member_reservations (
 session_id VARCHAR(191) NOT NULL,
 task_id VARCHAR(64) NOT NULL,
 owner VARCHAR(191) NOT NULL,
 machine_id VARCHAR(191) NOT NULL DEFAULT '',
 kind VARCHAR(12) NOT NULL,
 state VARCHAR(12) NOT NULL,
 attempt INT NOT NULL DEFAULT 1,
 tombstone TINYINT(1) NOT NULL DEFAULT 0,
 dispatch_json JSON NULL,
 created_at DATETIME(6) NOT NULL,
 lease_until DATETIME(6) NOT NULL,
 cancel_sent_at DATETIME(6) NULL,
 next_check_at DATETIME(6) NULL,
 settled_at DATETIME(6) NULL,
 PRIMARY KEY (session_id),
 KEY idx_amr_task_state (task_id, state),
 KEY idx_amr_state_lease (state, lease_until),
 KEY idx_amr_owner (owner)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
