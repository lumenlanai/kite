-- 用户自己说清「委托默认派给谁」，取代由代码猜。
--
-- 此前生态应用（鹿灯）派活不指定目标时，preferredDeerlightAgent 会按「该机器上最近活跃
-- 会话用的是哪个智能体」挑一个。2026-07-30 鹿灯委托首次真跑就因此去了 codex——用户既没选、
-- 也无从知道存在这条规则。有了本表，缺省来自用户的明示，猜只作最后兜底。
--
-- 每账号一行；两列都可为空串 = 该项不设默认，仍走既有兜底。
-- 不校验机器/智能体此刻是否在线：设置是长期意愿，机器离线是当下事实，派活时才判定。

CREATE TABLE IF NOT EXISTS deerlight_delegation_defaults (
  account_id        VARCHAR(64)  NOT NULL,
  default_machine_id VARCHAR(256) NOT NULL DEFAULT '',
  default_agent     VARCHAR(128) NOT NULL DEFAULT '',
  updated_at        DATETIME(6)  NOT NULL,
  PRIMARY KEY (account_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
