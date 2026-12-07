-- v0.10.25：关键变更从断头路改成「问你 → 你批 → 领队亲自做 → 留痕」。
--
-- 2026-09-03 生产实撞（行动 ap_ac04cedb）：领队把「对齐发布分支」那一步声明成
-- ["workspaceWrite","destructive"]，派发前被判 unattended_needs_human 拦下，行动停在等人。
-- 界面给的三个选项是「换个方式办 / 我调整过了，现在再试一次 / 结束这个行动」——
-- 没有一个是「我批准，去做」。owner：「它不应该是一个获取授权的过程么？为什么变成了断头路？」
--
-- 「关键变更必须人拍板」这条红线没错，错的是它落地成了「关键变更一律做不了」。
-- 这张表让「用户点头」本身成为一个持久事实。
--
-- 🔴 主键就是它的窄度：一场行动 × 一步 × 一组动作面。三者任一不同就是另一把授权，
-- 查不到即等于没有——换一步、换一场、动作面变大都必须重新问。
-- consumed_at 让它只能用一次：同一步重试或返工要重新问，不留长期口子。
CREATE TABLE IF NOT EXISTS action_scope_grants (
  owner        VARCHAR(191) NOT NULL,
  project_id   VARCHAR(64)  NOT NULL,
  node_id      VARCHAR(64)  NOT NULL,
  scopes_key   VARCHAR(255) NOT NULL,
  scopes_json  JSON         NOT NULL,
  decision     VARCHAR(16)  NOT NULL,
  decided_by   VARCHAR(191) NOT NULL,
  decided_at   DATETIME(3)  NOT NULL,
  consumed_at  DATETIME(3)  NULL,
  created_at   DATETIME(3)  NOT NULL,
  PRIMARY KEY (owner, project_id, node_id, scopes_key),
  KEY idx_action_scope_grants_project (owner, project_id, decided_at),
  -- 授权只对这一场行动有效：行动被删，授权跟着走。留着它就是留一把指向不存在的东西的钥匙。
  CONSTRAINT fk_action_scope_grant_project
    FOREIGN KEY (project_id) REFERENCES action_projects(id) ON DELETE CASCADE
-- 🔴 collation 跟行动系其它表一律 utf8mb4_bin（见 0097 / 0094）：混用会在 join 那一刻
-- 报 Illegal mix of collations，而那是只有带真库跑才暴露的错。
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
