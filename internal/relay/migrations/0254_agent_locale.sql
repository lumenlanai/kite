-- v0.27.1 DI：给智能体的文字按语言选（设计 报告/DI/设计稿.md v2 §3.1、§10.1）。
-- account_ui_prefs.locale：'zh' / 'en'；NULL = 还没选过，按 zh 读。
-- sessions.agent_locale：会话新建时记下的语言；'' = 改动之前的旧会话，按 zh 读。
-- 只加列，不回填：旧行按 zh 读，与改动前的行为一致；迁移保持纯加法，旧镜像不读这两列，可安全退回
-- （scripts/release_migration_compat.py）。
ALTER TABLE account_ui_prefs ADD COLUMN locale VARCHAR(8) NULL;
ALTER TABLE sessions ADD COLUMN agent_locale VARCHAR(8) NOT NULL DEFAULT '';
