-- 0186 设备类型标签（v0.25 · S2-14）：开发机 / 环境机 / 生产机；空 = 未分类。
--
-- 背景：设备里有几台只作跳板或 runner，不能用来派活；智能体统筹资源时也分不清哪台能用。
-- 类型由用户设置，网页与 MCP 写同一列、读同一列。
-- 取值：dev 开发机 / env 环境机 / prod 生产机 / ''（未分类，保持现有行为：照常可派活）。
--
-- 用常量 DEFAULT ''（非表达式），GTID-safe（见 0013 的说明）。纯加法：旧镜像不读这一列，回退安全；
-- daemon 重连的 UPSERT 不碰它（同 display_name，重连不得覆盖用户设的值）。
ALTER TABLE machines ADD COLUMN machine_kind VARCHAR(16) NOT NULL DEFAULT '';
