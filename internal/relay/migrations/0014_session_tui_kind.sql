-- 0014 会话 tui / kind 字段持久化（[plan 07 P1-9 Fix A / AC-15]）。
-- 此前 Session.TUI / Kind 仅内存态：relay 重启 Hydrate 从 DB 回填时回落 Go 零值（tui=false、
-- kind=空），导致已结束 TUI 会话被 web 当 headless 聊天流渲染（P1-9 web bug 治本根因）。
-- 持久化两列后跨重启回显正确。
--   tui：本会话是否跑在「真·交互 TUI 进 PTY」模式（[plan 13 M0]），随 session.started 落入。
--   kind：会话类别（[plan 15]）——'shell'=远端原生 shell 终端；空=agent 会话。
-- 常量 DEFAULT（非表达式），兼容阿里云 RDS GTID 强一致（见 0008 教训：表达式 DEFAULT 被拒）。

ALTER TABLE sessions ADD COLUMN tui TINYINT(1) NOT NULL DEFAULT 0;
ALTER TABLE sessions ADD COLUMN kind VARCHAR(32) NOT NULL DEFAULT '';
