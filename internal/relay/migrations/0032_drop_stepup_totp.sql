-- 0032 退役 step-up TOTP 子系统（v0.4.3 plan02 增量1b）：TOTP step-up 二次鉴别已全部重构为「操作密码」门
-- （删机器/发起分享/删档/开 shell 挂操作密码、撤分享去门、首接机门已摘），stepup_totp 表不再被任何代码读写。
-- 前端从未建 TOTP UI、prod 门不可满足，表实为空——DROP 安全。回滚：如需恢复 step-up 另建 0029 同构表 + 复原代码。
-- 不删 0029 建表迁移文件（runner 按文件名 ledger·历史留证），仅新增本 DROP。

DROP TABLE IF EXISTS stepup_totp;
