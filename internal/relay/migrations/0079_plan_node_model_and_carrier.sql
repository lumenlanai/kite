-- v0.10.3 plan03：每一步能指定用哪个模型、想多深，以及要不要人看着。
--
-- 背景：机器上的束策略里，用户用自然语言写清了「这台机器上的这个智能体该用什么模型」
-- （路由说明是自由文本，云鸢不认识各家的取值形态——claude 收 `opus` 这样的别名，
-- codebuddy 收 `glm-5.3` 这样的白名单 ID，两者毫无交集）。领队读得懂那句话，
-- 于是由它把结论填进计划节点，云鸢只负责原样传到目标机，翻成 argv 是 daemon 那张按家分派表的事。
--
-- attended 是承载选择：行动派出去的活默认走一次性非交互调用（没有人在旁边回答审批），
-- 只有领队明确说这一步需要人看着时才起 PTY 会话。存量行为 FALSE，与新默认一致。
--
-- 三列都可空 / 有默认值：存量计划与存量工单一个字不用改，读出来就是「没要求」。
ALTER TABLE action_plan_nodes
  ADD COLUMN model    VARCHAR(128) NOT NULL DEFAULT '' AFTER concurrency_safe,
  ADD COLUMN effort   VARCHAR(32)  NOT NULL DEFAULT '' AFTER model,
  ADD COLUMN attended BOOLEAN      NOT NULL DEFAULT FALSE AFTER effort;

-- 工单上留一份：重试与「等到名额后补派」都从工单重建派发，不必回头再查一次计划节点。
ALTER TABLE work_orders
  ADD COLUMN model    VARCHAR(128) NOT NULL DEFAULT '' AFTER target_agent,
  ADD COLUMN effort   VARCHAR(32)  NOT NULL DEFAULT '' AFTER model,
  ADD COLUMN attended BOOLEAN      NOT NULL DEFAULT FALSE AFTER effort,
  -- 「要求了但没生效」的可选项，由目标机跑完后回报。它不能放进 resource_plan_json：
  -- 那份计划一旦写下就逐字节不可变，而这一项恰恰要等执行完才知道。
  ADD COLUMN unapplied_options JSON NULL AFTER attended;
