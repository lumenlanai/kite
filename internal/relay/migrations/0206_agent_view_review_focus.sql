-- 待看记录带结构化「评审重点」（标题 + 逐条，每条可选落点路径）：智能体请用户看调试页时附上，
-- 待决卡与调试面板读同一份。没有就是 NULL，界面两处都不出现。回滚到旧镜像时旧代码不读这一列。
ALTER TABLE agent_view_requests ADD COLUMN review_focus JSON NULL;
