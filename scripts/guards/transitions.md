# 过渡台账（transitions）

<!-- guard:current-version v0.51.0 -->
> 当前版本线取自文首的守门标记。

这份台账登记为平滑过渡而暂时保留的兼容分支、过渡开关、双写或双读、回落路径和旧接口垫片。
每项都要列出删除条件。条件满足时同时删除兼容代码和对应的台账条目。

## 规则

1. **注释开头带 `compat:` / `legacy:` / `shim:` / `Deprecated:` 标签的文件必须在本台账有行**（标识符、文案和普通句子里出现这几个词不算）：「位置」列里写该文件（或其所在目录）的仓内路径（反引号包起来）。
   `scripts/check_guards.py` 的 G-T1 会扫描，未登记的文件报告 / 阻断。
2. **每一行都要有可判定的删除条件**，能用指标判定的写明指标（计数器、占比、天数），不能用「观察一段时间」。
3. **到期版本**列写固定删除版本（写作 `0.50.0`，前面的 v 可省）；写了版本的，**当前版本线 ≥ 该版本而这一行还在，G-T1 报警**——要么删掉兼容并删除本行，要么续期（改成更晚的版本并在条件里写明续期理由）。没有固定版本的写 `—`，由判定指标驱动。
4. 代码注释里写 `remove in vX.Y.Z`（或 `删除于 vX.Y.Z`）的，同样按到期版本检查；到期而注释未更新也报警。
5. 删除一行 = 对应兼容代码已经删除。删代码的 PR 同时删这一行。
6. 每次发版收口时更新上面的「当前版本线」。

不在这里登记的：与「过渡」无关的现役能力（例如 headless 通道本身是无人值守链路的正路，不是兼容物），
以及一次性脚本（归 scripts/oneoff 目录，文件头写 `删除条件:`）。

## 台账

| 编号 | 项 | 位置 | 引入 | 删除条件 | 判定指标 | 负责人 | 到期版本 |
|---|---|---|---|---|---|---|---|
| T-01 | 旧网页「等你看的」读接口 `GET /v1/debug-asks` 与调试历史合并读的兼容计数 | `internal/relay/metrics.go` | ≤ 0.44.0 | 删除 `GET /v1/debug-asks`、计数器 `kite_relay_debug_compat_calls_total` 与 `notifyCompatContext` 整套，同 PR 删除台账行。生产计数器部署即清零、MCP 无指标读取工具，读不到连续 14 天的事实；改按版本判定（主持 2026-12-16 交 D-V50 定）。续期至 0.52.0（主持 12-20 裁定）：生产 relay 仍为核心 0.49.10，前提所需的 0.50 指标 / 字段不存在或无法读取（「应用」报告／PROD-RO／报告.md）；云版换钉到 ≥0.50 后再核。 | relay 配置的网页最低兼容版本 `KITE_RELAY_WEB_MIN_VERSION` ≥ 0.44.0，MCP 的 `kite_list_ended_debug_asks` 不再经兼容合并读，团队版 `team_surface_test.go` 不再断言这条路由 | relay 负责人（主持指派） | 0.52.0 |
| T-02 | 智能体行的 `detail` 兼容文案（`AgentInfo.Detail`，`// Deprecated:`） | `internal/relay/registry.go` | ≤ 0.44.0 | 最低兼容版本：核心网页 0.44.0 起只读 `attentionKind`，不渲染 `detail`。删除字段与 `app.go` 里的赋值；须先确认原生 App 最低受支持版本也只读 `attentionKind`，且云版、团队版钉的核心版本 ≥ 0.44.0。续期到 0.52.0：云版 main 钉核心 0.49.10、团队版 main 钉 0.46.8（均 ≥0.44.0），但原生 App 仓 main`attentionKind` 检索 0 条，Android `KiteModels.kt:121` 与 iOS `KiteWireView.swift:39` 仍保留并读取 `detail`，App 前提不满足（gh api 只读核实） | 受支持客户端里读 `detail` 的为 0（以 App 最低受支持版本与下游钉版为准） | relay 负责人（主持指派） | 0.52.0 |
| T-04 | 旧版 daemon 的 hello 不带 `StartingRuns` 时，按成员占位租约判「启动中」（`helloStartingFor`，`// compat:`） | `internal/relay/daemon_reconcile_guard.go` | 0.49.0 | 最低兼容版本：核心 0.48.3。机群中已没有低于核心 0.48.4 的 daemon 后删除这条回落。续期至 0.52.0（主持 12-20 裁定）：生产 relay 仍为核心 0.49.10，前提所需的 0.50 指标 / 字段不存在或无法读取（「应用」报告／PROD-RO／报告.md）；云版换钉到 ≥0.50 后再核。 | 生产与团队版在线机器中核心版本低于 0.48.4 的 daemon 台数为 0 | relay 负责人（主持指派） | 0.52.0 |
| T-05 | 快照请求 `afterSeqSet` 标记：显式 `afterSeq=0` 从头正序读（`ConvSnapshotRequest.AfterSeqSet`、convproj `window`） | `wire/conv.go` | 0.49.0 | 最低兼容版本：0.49.0，更早的 daemon 忽略此字段，退回取最新一页。删除版本：无（永久字段）：它是 wire 的正式字段，不是兼容垫片，登记只为写明旧 daemon 的降级行为 | 不适用（永久字段） | relay 负责人（主持指派） | — |
| T-06 | 守卫读取只带 `p` 的旧条目 | `kit/secretguard/guard.go`、`kit/secretguard/fingerprint.go` | ≤ 0.49.0 | 删除守卫旧前缀读取；同 PR 一起删除只为这次退役上报的信号：`wire.Hello`/`wire.Heartbeat` 的 `LegacyData`、常量 `wire.LegacyDataGuardPrefilter`、`RemoteMachineInfo.LegacyData`、relay `registry.Machine.LegacyData` 及其展示，守卫的 `LegacyCount`。续期至 0.52.0（主持 12-20 裁定）：生产 relay 仍为核心 0.49.10，前提所需的 0.50 指标 / 字段不存在或无法读取（「应用」报告／PROD-RO／报告.md）；云版换钉到 ≥0.50 后再核。 | 生产在线 daemon 均已升级至核心 0.50 或更新版本，且心跳均无 `guard.legacy-prefilter`，按机群视图核实 | daemon 负责人 | 0.52.0 |
| T-07 | relay 读取 v1 记录对象 | `internal/relay/history_record.go`、`internal/relay/conv_v1_convert.go`、`internal/relay/conv_prune.go`、`internal/relay/purge.go`、`internal/relay/storage_files_worker.go`、`internal/relay/conv_store_mysql.go` | ≤ 0.49.0 | 删除 v1 读取和对象；同 PR 一起删除转写任务 `conv.v1.convert`（`conv_v1_convert.go` 整个文件）、gauge `kite_relay_conv_v1_remaining`、`wire.HistorySessionPage.LegacyRecords` 与 `historyToolList` 的剩余数统计、`convPrune` 里的暂存清理段、`fencePurgeArchives` 与 `purgeStorageItemPass` 里的暂存分支、`deleteConvV1Stage` 对墓碑的接受，以及 `conv_store_mysql.go` 里的 `purgeTicketArchivesNamingSessionTx`。删除时一并判断 conv.prune 的注册门是否恢复按后端判断（#389，CR-171-OP2 观察 B）。续期至 0.52.0（主持 12-20 裁定）：生产 relay 仍为核心 0.49.10，前提所需的 0.50 指标 / 字段不存在或无法读取（「应用」报告／PROD-RO／报告.md）；云版换钉到 ≥0.50 后再核。 | `kite_relay_conv_v1_remaining == 0`，且 `conv_streams` 无 `state='converting'`、`session_id` 以 `v1c:` 开头的暂存流，且无 `v1c:` 开头的 `deleted` 行 | relay 负责人 | 0.52.0 |
| T-08 | 旧 `kite_tools` 上报转换 | `internal/relay/app.go` | ≤ 0.49.0 | 删除 `legacyTools` 转换。续期到 0.52.0：云版 main 钉核心 0.49.10（≥0.49.0）满足，但团队版 main 钉核心 0.46.8（<0.49.0），且两仓均未配置 `KITE_RELAY_DAEMON_MIN_VERSION`，不满足（gh api 只读核实 go.mod 与 package.json） | 各下游 `KITE_RELAY_DAEMON_MIN_VERSION` 对应核心版本均 ≥ 0.49.0 | relay 负责人 | 0.52.0 |
| T-09 | 文件面板无监听能力时整列刷新（`watchCapable`） | `web/src/components/FileDrawer.vue` | 0.50.0 | 删除网页针对未声明 `file-tree-watch` 的降级分支。续期到 0.52.0：云版 main 钉核心 0.49.10（<0.50.0）、团队版 main 钉 0.46.8（<0.50.0），不满足（gh api 只读核实） | 各下游最低兼容版本对应核心版本均 ≥ 0.50.0 | 网页负责人 | 0.52.0 |
| T-11 | 守卫新条目仍输出 `p` | `kit/secretguard/fingerprint.go` | 0.50.0 | 新条目只写 `m` 与 `c`，验证 0.50 仍能读并命中。续期到 0.52.0：各下游维护线的回滚下限均 ≥ 0.50.0 不满足——云版 main 钉核心 0.49.10、团队版 main 钉 0.46.8（gh api 只读核实） | 各下游维护线的回滚下限均 ≥ 0.50.0 | daemon 负责人 | 0.52.0 |
| T-12 | 迁移前已发出的初始投递，就绪时刻为空时重放窗口退回创建时间（`replayBase` 中 `Generation` 非空的回落，以及 SQL 里 `CASE … WHEN d.generation<>'' THEN d.created_at`） | `internal/relay/session_delivery.go`、`internal/relay/session_delivery_reads_cl.go`、`internal/relay/session_delivery_store.go` | 0.50.0 | 删除这条回落，就绪时刻为空的初始投递一律按未就绪处理。续期至 0.52.0（主持 12-20 裁定）：生产 relay 仍为核心 0.49.10，前提所需的 0.50 指标 / 字段不存在或无法读取（「应用」报告／PROD-RO／报告.md）；云版换钉到 ≥0.50 后再核。 | 重放窗口只有 1 小时：0.50.0 上线满 1 小时后，`session_deliveries` 中 `initial_ready_at IS NULL AND generation<>''` 且仍待送达的初始投递为 0 | relay 负责人 | 0.52.0 |
| T-13 | 按 `addon.host.v1` 过滤会话工具清单 | `internal/relay/mcp_gateway.go` | 0.50.0 | 删除按能力位过滤插件工具的分支。续期到 0.52.0：云版 main 钉核心 0.49.10（<0.50.0）、团队版 main 钉 0.46.8（<0.50.0），均未配置 `KITE_RELAY_DAEMON_MIN_VERSION`，不满足（gh api 只读核实） | 下游 `KITE_RELAY_DAEMON_MIN_VERSION` 对应核心版本均 ≥ 0.50.0 | relay 负责人 | 0.52.0 |
| T-14 | 退役的四个插件管理工具名与 `mcp_op_moved` | `mcptools/names.go`、`mcptools/arguments.go`、`internal/daemon/mcp_server.go`、`internal/relay/compat_hits.go` | 0.50.0 | 删除退役提示、转发与审计计数，旧调用收到普通 `unknown_tool` | 生产 `mcp.compat.hit` 中 `renamed` 与 `op_moved` 连续 30 天为零。自部署审计版起算，回滚或审计缺数据后重算 | relay 与 daemon 负责人 | 0.52.0 |
| T-15 | 已回填运维服务的旧工具名 | `internal/relay/mcp_gateway.go` | 0.50.0 | 删除旧名提示与对应计数 | 生产 `mcp.compat.hit` 中 `vendor` 连续 30 天为零。自部署审计版起算，回滚或审计缺数据后重算 | relay 负责人 | 0.52.0 |
| T-16 | 团队版使用的旧 MCP 服务和说明组件导出 | `web/src/kite-core/components.ts` | 0.50.0 | 删除 `McpServicesPanel`、`SkillPanel`、`McpBindDialog`、`SkillDialog`、导出与两个旧测试文件。续期到 0.52.0：团队版 main 的 `apps/kite-web/src/components/team/TeamAgentAccess.vue` 仍从 `@lumenlanai/kite-web/components` 导入 `McpServicesPanel` 与 `SkillPanel`，`git grep` 不为零（gh api 只读核实） | 团队版 main 对这些组件的 `git grep` 为零 | 网页与团队版负责人 | 0.52.0 |
| T-17 | 旧 `POST /v1/machines/:id/upgrade` 保留原有拒绝口径，审计带 `legacy=1` | `internal/relay/api.go`、`internal/relay/machine_ops.go` | 0.49.1 | 核心网页从 0.44 起通过预览确认。团队版、云版均停止调用后删除路由，返回 404。续期到 0.52.0（主持 12-20 裁定）：生产与团队版连续 14 天无该路由调用、legacy=1 升级审计为零的证据入档。 | 生产与团队版的 `machine.upgrade` 审计中 `legacy=1` 连续 14 天为 0 | relay 负责人（主持指派） | 0.52.0 |
| T-18 | 没有 `attemptId` 的旧 planned 名单可由新 relay 接手 | `internal/relay/upgrade_shutdown.go` | 0.49.1 | 0.49.1 部署后，等待旧名单结清或超过 24 小时 TTL；删除时只接受带 `attemptId` 与 `listSize` 的完整名单。续期到 0.52.0（主持 12-20 裁定）：团队版等下游已运行 ≥0.49.1 满 24 小时（团队版现钉 0.46.8，直升 0.51 时会带着无 attemptId 的旧名单）；退役时执行器与 healthy 回报共用完整名单校验，两种先后顺序各有用例。 | 生产库中 planned 且无 `attemptId` 的记录数为 0 | relay 负责人（主持指派） | 0.52.0 |
| T-19 | 本人发起的删机清除票借用 `decision_id` 当组键：同一次删机里同一账号的各批票记首票号，在「等你决定」里成一张卡、一次确认或拒绝整组 | `internal/relay/purge.go`、`internal/relay/storage_files_cleanup.go`、`internal/relay/storage_files_decisions.go` | 0.50.2 | 票表有了专门的组列（需要迁移）并改由组列成组后，删除对 `decision_id` 的借用及按 `actor_kind='user' AND decision_id<>''` 分流的判断 | 库中 `actor_kind='user' AND decision_id<>''` 且尚未结束（previewed、confirmed、executing）的票为 0 | relay 负责人 | 0.52.0 |
| T-20 | 旧 daemon 的会话级 send_now_capability 上报（只合并会话 SendNowMode） | `internal/relay/runtime_options.go`、`wire/runtime_options.go` | ≤ 0.49.0 | 允许低于 0.49.0 的 daemon 接入的部署（未配置 daemon 最低版本的部署，含团队版自托管）全部落实最低版本 ≥0.49.0。 | 各部署 daemon 最低版本配置均 ≥0.49.0，低于 0.49.0 的 daemon 接入台数为 0 | relay 负责人 | 0.52.0 |
| T-21 | 五家运维插件 1.0 版的资源动作旧规则（`start/stop_server`、`delete_<kind>`、Postmark / 火山引擎两条特例） | `internal/relay/ops_overview.go` | 0.51.0 | 生产与团队版里五家运维插件的安装版本全部为 1.1 版后删除旧规则与对应 actionCalls 分支 | 生产与团队版 `kite_list_plugins` 统计的五家插件安装版本全部为 1.1 | relay 负责人 | 0.53.0 |
| T-22 | 旧书签 / 外部链接 `/ops?…` 跳转到 `/apps/ops?…` | `web/src/router/legacyRedirects.ts` | 0.51.0 | 删除 `/ops` 重定向 | `legacyRedirects` 命中计数连续 30 天为 0 | 网页负责人 | 0.55.0 |
| T-23 | 托管观察发给电脑端的 `permissionKind` 固定为 `remote_shell`（`wire.WatchStart.PermissionKind`，`// compat:`）与 `session_watches.permission_kind` 列 | `wire/watch.go`、`internal/relay/watch.go` | 0.49.16 | 最低兼容版本：核心 0.49.15、0.51.0 的 daemon。最低支持的 daemon 已按档位类别判断后，删除字段、常量与存储列 | 生产在线机器中仍按 `allow_all` 名单判断的 daemon（0.49.15、0.51.0）台数为 0 | relay 负责人（主持指派） | 0.52.0 |
| T-24 | 清单 1.0 / 1.1 的 `credentials` 读成一种填密钥的连接方式（`ConnectMethods`），沿用原来的 `_meta` 交付 | `internal/relay/addon/manifest_rules.go`、`pluginsdk/manifest/rules.go` | 0.52.0 | 最低兼容版本：清单协议 1.0。删除后低于 1.2 且带 `credentials` 的插件报需要更新 | 官方插件目录在用版本全部为 1.2 | relay 负责人（主持指派） | 0.56.0 |
| T-25 | 电脑端、代跑服务没有代发能力（`addon.fetch.v1` / `fetch.v1`）时提示更新 | `wire/plugins.go`、`internal/relay/runner.go` | 0.52.0 | 最低兼容版本：核心 0.51 的 daemon。支持的最低电脑端 ≥ 0.52 后删除这条提示分支 | 受支持部署里低于 0.52 的电脑端与代跑服务为 0 | relay 与 daemon 负责人 | 0.56.0 |
| T-26 | 插件目录双字段 `plugins` 与 `protocolReleases["1.2"]` | `internal/relay/addon/index.go` | 0.52.0 | 最低兼容版本：核心 0.50。不再支持 0.51 及更早核心后删除，目录仓同时把 1.2 并回 `plugins` | 受支持部署里 0.51 及更早核心为 0 | relay 负责人（主持指派） | 0.56.0 |
| T-27 | 插件密钥的旧列 `secret_ct`，以及空的 `auth_kind`、`method_id`、`recipient_json` | `internal/relay/mcp_store.go`、`internal/relay/mcp_binding.go`、`internal/relay/connect_expiry.go` | 0.52.0 | 0.51 写入的行由 0.55 的巡检转成保险箱条目；删除时一起删双列判断与启动时的孤儿清理 | 巡检剩余旧行计数为 0 | relay 负责人（主持指派） | 0.56.0 |
| T-28 | `PluginView.credentials` / `credentialState` / `credentialLabel` 与 `connection` 并存 | `wire/plugins.go`、`web/src/wire/plugins.ts` | 0.52.0 | 最低兼容版本：网页 0.51 与原生 App。原生 App 最低受支持版本只读 `connection` 后删除旧三项 | 受支持客户端里读旧三项的为 0 | relay 与网页负责人 | 0.56.0 |
