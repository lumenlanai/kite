-- 0015 会话归档存机器显示名（[修真机反馈：归档列表「机器」列显 UUID 而非名称]）。
-- 此前归档只存 machine_id；web 靠 fleet 快照 machineLabel 解析显示名，机器一旦从 registry 驱逐
-- （重接入换新 id / 已撤）就解析不到、回落裸 UUID。归档是历史记录、应自包含——归档创建时（机器几乎
-- 必然还连着，会话刚结束）由 relay 从 registry 解析 DisplayName||Hostname 存此列，机器日后消亡仍能显名。
-- 常量 DEFAULT（非表达式），兼容阿里云 RDS GTID 强一致（见 0008 教训：表达式 DEFAULT 被拒）。

ALTER TABLE session_archives ADD COLUMN machine_name VARCHAR(255) NOT NULL DEFAULT '';
