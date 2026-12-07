-- v0.16.4：成员动态按行动查。
--
-- 行动记录里的「成员动态」以前从账号最早一条事件开始顺序往后读、在内存里筛出属于这条行动的，
-- 账号历史越长越慢，跟这条行动有多少事件无关。现在改按「这条行动的成员会话」直接查，
-- 需要 (owner, session_id, cursor_id) 索引：先按账号和会话定位，再按游标倒序取一页。
--
-- 只加索引，不动列、不动数据；InnoDB 在线建索引，不锁写。事件留存 7 天，表不会无限长。
-- 显式要求原地、不锁表：做不到时直接报错，而不是悄悄退化成拷贝整张表并挡住写入。
ALTER TABLE agent_events ADD INDEX idx_agent_events_session (owner, session_id, cursor_id), ALGORITHM=INPLACE, LOCK=NONE;
