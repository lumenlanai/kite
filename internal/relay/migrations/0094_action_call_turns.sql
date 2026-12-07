-- v0.10.19 A1：无人值守链路的过程留存——领队与执行体共用一张表。
--
-- ── 为什么不复用 action_worker_turns（0073）──────────────────────────────
--
-- 那张表建于 v0.9.1，为**PTY 会话**的执行智能体而建：写入点 recordWorkerTurn 挂在
-- wire.TypeTurnDone 上，先 daemonSessionForEvent 拿到会话，再按 (work_order_id, attempt) 落行。
--
-- 而 v0.9.4 之后，行动派出去的活全部改走 headless 一次性调用——**它没有会话、
-- 也不会发 turn.done**。于是那条写入路径从此一次都不会触发：
-- 2026-08-28 复核生产，`action_worker_turns` **全表 0 行**，而界面上每一步都还挂着
-- 「看过程」按钮，点开是「这一步并没有可看的过程。」
--
-- 这是承载转向留下的孤儿：**能力建在旧承载上，承载换了能力没跟过来，入口还留着。**
-- 0073 那张表原样保留（Windows / ConPTY 未支持时仍会回落到 PTY 承载），
-- 这一张管的是 headless 这条正路。
--
-- ── 为什么领队和执行体共用一张 ────────────────────────────────────────────
--
-- 它们在这条链上是同一种东西：一次 headless 调用，reqId 由 relay 铸，
-- 进度经同一条 RemoteAgentProgress 通道报上来，收在同一个 HeadlessCall.Notes 里。
-- 分两张表就要把同一份写入逻辑写两遍，而「同一件事写两处」正是这一版之前反复踩的坑。
--
-- 用户 2026-08-28 的原话：「同步都不知道领队历史做了什么？状态应该流式向下滚」。
-- 那天领队一轮跑了 544 秒、另一场 639 秒，界面上始终只有一行原地刷新的当前命令；
-- 而执行体这边，界面给了「看过程」的入口却永远是空的。两半是同一个缺口。

CREATE TABLE IF NOT EXISTS action_call_turns (
  owner           VARCHAR(191) NOT NULL,
  project_id      VARCHAR(64)  NOT NULL,
  -- req_id 是这次 headless 调用的标识（relay 铸，lead_ 前缀）。
  -- 它就是「哪一次调用」——领队的一轮、执行体的一次执行，各自一个。
  req_id          VARCHAR(191) NOT NULL,
  -- 同一次调用内单调递增，就是「第几步」。
  seq             BIGINT UNSIGNED NOT NULL,
  -- lead / worker。同一场行动里两者的过程都在这张表，按它区分。
  kind            VARCHAR(16)  NOT NULL DEFAULT '',
  -- 领队的这一轮在干什么（plan / evaluate）；执行体为空。
  purpose         VARCHAR(32)  NOT NULL DEFAULT '',
  -- 执行体才有：这一步是哪张工单的第几次执行。领队留空 / 0。
  work_order_id   VARCHAR(64)  NOT NULL DEFAULT '',
  attempt         INT UNSIGNED NOT NULL DEFAULT 0,
  machine_id      VARCHAR(191) NOT NULL DEFAULT '',
  agent           VARCHAR(191) NOT NULL DEFAULT '',
  -- 阶段码（reading / searching / …）。界面按码查话，认不出就不显示——
  -- 它是文案契约的一部分，不是内容。
  code            VARCHAR(64)  NOT NULL DEFAULT '',
  -- 这一刻在执行的动作原文，与 agent 产出的文本片段。
  -- 它们是**内容**不是文案：用哪种语言由用户决定，不经文案表（同 HeadlessCall.NoteAction）。
  action          TEXT NOT NULL,
  text            TEXT NOT NULL,
  created_at      DATETIME(6)  NOT NULL,
  PRIMARY KEY (owner, req_id, seq),
  KEY idx_call_turn_project (owner, project_id, req_id),
  KEY idx_call_turn_order (owner, work_order_id, attempt),
  CONSTRAINT fk_call_turn_project
    FOREIGN KEY (project_id) REFERENCES action_projects(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
