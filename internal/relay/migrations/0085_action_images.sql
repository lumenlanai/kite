-- v0.10.6 C8：新建行动能贴图。
--
-- 缘由（2026-08-22 用户复核）：「新建行动无法贴图，太不方便了，想描述问题都很难」。
-- 会话的输入框早就支持粘贴截图，行动的不支持——而行动恰恰是**用来描述一个问题**的地方，
-- 一张截图顶三段话。
--
-- 🔴 为什么不能复用 blob 暂存：那是给会话用的**十分钟内存暂存**，取走即弃；
-- 行动要活很久，用户几天后回来还要看得到自己当初贴的那张图，领队也要能读到它。
-- 所以创建行动时就把字节从暂存搬进这张表，与这场行动同生共死（外键级联删）。
CREATE TABLE IF NOT EXISTS action_images (
  id         VARCHAR(64)  NOT NULL,
  owner      VARCHAR(191) NOT NULL,
  project_id VARCHAR(64)  NOT NULL,
  -- 用户贴上来时那张图的名字，只用于界面显示；空则由界面兜一个。
  name       VARCHAR(255) NOT NULL DEFAULT '',
  mime       VARCHAR(64)  NOT NULL,
  bytes      MEDIUMBLOB   NOT NULL,
  size_bytes INT UNSIGNED NOT NULL DEFAULT 0,
  created_at DATETIME(6)  NOT NULL,
  PRIMARY KEY (id),
  KEY idx_action_images_project (owner, project_id, created_at),
  CONSTRAINT fk_action_image_project
    FOREIGN KEY (project_id) REFERENCES action_projects(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
