-- v0.11.0 C6：调试页工具条的快捷键设置要「记住」。
--
-- 缘由：每条调试隧道是一个**独立子域**（这正是它换来的隔离），于是 localStorage 也彼此隔离——
-- 用户在一条隧道上改的快捷键，换一条调试页就没了，等于每次都要重设。所以偏好必须落在服务端、
-- 按账号存，开新隧道时由 relay 注入带下来。
--
-- 存的是不透明 JSON：relay 只负责收发与体积上限，键的语义归工具条（与 onboarding_state.checklist 同范式）。
CREATE TABLE IF NOT EXISTS debug_toolbar_prefs (
  account_id VARCHAR(191) NOT NULL,
  prefs      JSON         NULL,
  updated_at DATETIME(6)  NOT NULL,
  PRIMARY KEY (account_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;
