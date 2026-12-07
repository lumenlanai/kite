-- v0.10.11 plan 03：agent 参数矩阵的缓存。
--
-- 缘由（用户 2026-08-25）：「提供机器和 agent 的时候需要把可用模型列表和思考深度
-- 当作 agent 参数矩阵给到领队」。
--
-- 在此之前，可选模型/深度只有一条路：用户在设置页点「重新读取可选项」时同步探一次
-- （目标机上真起一个 CLI 进程、约十几秒），结果直接回给那次 HTTP 请求，一个字节都没留。
-- 于是领队看不到「这台机器上还有哪些模型」，只能从用户手写的那句自然语言里猜——
-- 2026-08-25 一场行动因此把一件重活整块派给了一台设成快模型的 codex，连着两轮被打回。
--
-- 一行一个「机器 × 家」。写入时机：设置页那次刷新顺手落一份。
--   · status/code —— 复用探测响应的语义码（ok / unsupported / unavailable）。
--     只有 ok 且清单非空才会被拿去给领队看，其余一律当作「这一家列不出可选项」。
--   · probed_at   —— 什么时候探的。陈旧值仍然给：模型清单不是每小时变的东西，
--     而「有得换」这个判断只要方向对就有用；真填错了目标机会如实回报没生效。
CREATE TABLE IF NOT EXISTS agent_run_options (
  machine_id   VARCHAR(64)  NOT NULL,
  agent        VARCHAR(64)  NOT NULL,
  status       VARCHAR(32)  NOT NULL,
  code         VARCHAR(64)  NOT NULL DEFAULT '',
  models_json  JSON         NOT NULL,
  efforts_json JSON         NOT NULL,
  probed_at    DATETIME(6)  NOT NULL,
  PRIMARY KEY (machine_id, agent)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
