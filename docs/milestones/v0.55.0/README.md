# 测试预算

`test-budget.json` 从上一个正式版本的标签 `0.54.2` 起算，上限 50 个净增 Go 测试函数（鼓励使用表驱动子测试 `t.Run` 合并相近场景）、3800 行净增测试代码（覆盖 `*_test.go`、`*.test.ts`、`web/e2e/`）。

按设计定稿（`0.55.0` 拆分一批 5 条核心实现路）分配：
- `L0`（协议 1.5 分层规则、权限上限 6、索引 tri-state、8 列过渡台账）：~330 行；
- `L1`（应用与插件分页、`usePluginsHub` 隔离、`AppPolicyDialog` 非应用单查保护、`Topbar` 宽屏修复）：~650 行；
- `L2`（核心文件预览扩展槽、`RawMaxBytes`、`AddonFile` 三拓扑与独立 `stage-file`、`kite-app-ui` `inline`/`transfer`、同 PR 删旧 + 启用 `G-PL1` Office 词、`ActionFilesTab` 修复）：~920 行（扣除同 PR 删除的旧 `officetext`/Office 前端测试行）；
- `L4`（核心通知渠道契约、`0375` 迁移重入与级联、先异步分发器、回填与断开记忆、`T-27` 非 OAuth 巡检、`notify.ChannelHost` 垫片、daemon MCP 接线、同 PR 删旧 + 启用 `G-PL1` 机器人词、`SettingsNotify`）：~810 行（扣除同 PR 删除的旧 `notify/webhook_test.go` 等）；
- `L6`（`action_insights` 双声明 4 态仲裁、`kite_list_action_insights` 远程隔离与批量聚合、内置 `web/apps/action-insights`）：~740 行；
- 余量 ~350 行预留给跨厂评审返工补测与安全回归。优先并入既有测试或用子测试组织，上限不是目标。

## 合并后一次定数（H-2）

五路合入后实测净增 46 个 Go 测试函数、6582 行测试代码。按已批准的 H-2 规则（不删有效回归断言，只整理样板与函数组织，合入 `release/v0.55.0` 前一次定数），行数上限定为实测值加 150，即 6732；函数上限仍为 50。上文的 3800 行及各路分配是设计时的估算，以本节为准。

| 来源 | 净增函数 | 净增行 |
| --- | ---: | ---: |
| `L0` | 3 | 237 |
| `L6` | 6 | 1121 |
| `L1` | 3 | 1325 |
| `L2` | 25 | 2092 |
| `L4` | 14 | 1784 |
| 集成整理（通知用例归并、夹具修正） | -5 | 23 |
| 合计 | 46 | 6582 |
