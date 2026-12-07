-- 0010 ended TUI 会话最终屏快照持久化（[plan 14 WS-6]）。
-- term_snapshot：会话结束时 daemon 上行的最终 PTY 回滚缓冲（base64，有界 ≤ daemon ring 256KB）。
-- web 点开已结束 TUI 会话时，relay 随 session.history 回灌成 term.snapshot.response 渲染最终画面
-- （取代当前空白）。非 TUI / 无输出会话留空串。MEDIUMTEXT 够存 256KB base64（~341KB < 16MB 上限）。
-- term_snapshot_seq：该快照截止处的 term.output 序号（web 去重用）。

ALTER TABLE sessions ADD COLUMN term_snapshot MEDIUMTEXT NULL;
ALTER TABLE sessions ADD COLUMN term_snapshot_seq BIGINT NOT NULL DEFAULT 0;
