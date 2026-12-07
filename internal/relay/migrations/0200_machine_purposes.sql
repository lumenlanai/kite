-- 0200 设备用途标签（v0.25.1 · C12）：账号级用途表 + 机器多对多引用。
--
-- 取代 0186 的单值 machines.machine_kind：一台电脑可以有多个用途（开发机、偶尔兼做 CI 机……），用途由用户自建，
-- 预置 dev / env / prod 三条（每个账号懒建，不可删、不可改名，只能开关 no_dispatch）。任一用途 no_dispatch=1 即该机不派活。
--
-- 存量数据由 Go 迁移函数 migrateMachinePurposes 一次性转入：machines.machine_kind 的现值 → 对应预置用途的一条引用。
-- 旧列不删：回退到 v0.25.0 的 relay 仍读它，删了会起不来；列留到下一版再删。
-- 纯加法、DDL 幂等；DEFAULT 只用常量。

CREATE TABLE IF NOT EXISTS machine_purposes (
    id          VARCHAR(64)  NOT NULL PRIMARY KEY,
    owner       VARCHAR(191) NOT NULL,
    name        VARCHAR(191) NOT NULL,
    name_key    VARCHAR(191) NOT NULL,
    preset      VARCHAR(8)   NULL,
    no_dispatch TINYINT(1)   NOT NULL DEFAULT 0,
    created_at  DATETIME(6)  NOT NULL,
    updated_at  DATETIME(6)  NOT NULL,
    UNIQUE KEY uq_machine_purposes_name (owner, name_key),
    UNIQUE KEY uq_machine_purposes_preset (owner, preset)
);

CREATE TABLE IF NOT EXISTS machine_purpose_refs (
    owner      VARCHAR(191) NOT NULL,
    machine_id VARCHAR(191) NOT NULL,
    purpose_id VARCHAR(64)  NOT NULL,
    PRIMARY KEY (owner, machine_id, purpose_id),
    KEY idx_machine_purpose_refs_purpose (purpose_id),
    KEY idx_machine_purpose_refs_machine (machine_id)
)
