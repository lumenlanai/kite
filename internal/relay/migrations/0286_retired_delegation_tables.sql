-- v0.30 YR C3: writers and APIs retired in v0.27.2. Drop children before their parent.
-- Each statement is safe to replay after a partial DDL commit on MySQL 8.0.13.
DROP TABLE IF EXISTS delegate_callback_outbox;
DROP TABLE IF EXISTS delegate_app_events;
DROP TABLE IF EXISTS delegate_app_event_heads;
DROP TABLE IF EXISTS delegate_shell_grants;
DROP TABLE IF EXISTS delegate_task_events;
DROP TABLE IF EXISTS orchestrator_profiles;
DROP TABLE IF EXISTS deerlight_delegation_defaults;
DROP TABLE IF EXISTS external_decision_events;
DROP TABLE IF EXISTS external_decisions;
DELETE FROM delegated_task WHERE origin_kind='app';
