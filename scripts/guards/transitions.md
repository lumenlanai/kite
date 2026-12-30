# 过渡台账（transitions）

<!-- guard:current-version v0.49.0 -->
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
| T-01 | 旧网页「等你看的」读接口 `GET /v1/debug-asks` 与调试历史合并读的兼容计数 | `internal/relay/metrics.go` | ≤ 0.44.0 | 最低兼容版本：核心网页 0.44.0 起改走 `GET /v1/decisions?kind=all`，不再读这里。删除接口、计数器与 `notifyCompatContext` 一套；须先让团队版 `team_surface_test.go` 不再断言这条路由，届时团队版换钉须同步改。原定 0.22.0，因无生产调用量证据、且下游测试仍断言该路由，续期到 0.50.0（主持 2026-12-16 裁定：0.50 核实零调用后删除） | `kite_relay_debug_compat_calls_total` 按 path、client 分组连续 14 天为 0；团队版 `team_surface_test.go` 已不再断言 `/v1/debug-asks` | relay 负责人（主持指派） | 0.50.0 |
| T-02 | 智能体行的 `detail` 兼容文案（`AgentInfo.Detail`，`// Deprecated:`） | `internal/relay/registry.go` | ≤ 0.44.0 | 最低兼容版本：核心网页 0.44.0 起只读 `attentionKind`，不渲染 `detail`。删除字段与 `app.go` 里的赋值；须先确认原生 App 最低受支持版本也只读 `attentionKind`，且云版、团队版钉的核心版本 ≥ 0.44.0 | 受支持客户端里读 `detail` 的为 0（以 App 最低受支持版本与下游钉版为准） | relay 负责人（主持指派） | 0.51.0 |
| T-03 | 旧版 daemon 上报 `download-retry-wait` 不带 `Level` 时保留失败徽标（`upgradeStatusFromEvent`，`// compat:`） | `internal/relay/autoupdate.go` | 0.49.0 | 最低兼容版本：核心 0.48.3。与「升级器最低兼容版本」机制同删：该机制已投产（核心 0.50.0），且云版已钉到核心 0.49.x 及以上 | 生产在线机器中不带 `Level` 上报 `download-retry-wait` 的 daemon 台数为 0 | relay 负责人（主持指派） | 0.50.0 |
| T-04 | 旧版 daemon 的 hello 不带 `StartingRuns`、且未声明 `CapHelloStartingRunsV1`、且版本低于 0.48.4 时，按成员占位租约判「启动中」（`helloStartingFor`，`// compat:`） | `internal/relay/daemon_reconcile_guard.go` | 0.49.0 | 最低兼容版本：核心 0.48.3。机群中已没有不带 `CapHelloStartingRunsV1` 且低于核心 0.48.4 的 daemon 后删除这条回落 | 生产与团队版在线机器中不带 `CapHelloStartingRunsV1` 且核心版本低于 0.48.4 的 daemon 台数为 0 | relay 负责人（主持指派） | 0.51.0 |
| T-05 | 快照请求 `afterSeqSet` 标记：显式 `afterSeq=0` 从头正序读（`ConvSnapshotRequest.AfterSeqSet`、convproj `window`） | `wire/conv.go` | 0.49.0 | 最低兼容版本：0.49.0，更早的 daemon 忽略此字段，退回取最新一页。删除版本：无（永久字段）：它是 wire 的正式字段，不是兼容垫片，登记只为写明旧 daemon 的降级行为 | 不适用（永久字段） | relay 负责人（主持指派） | — |
| T-06 | 旧 `POST /v1/machines/:id/upgrade` 保留原有拒绝口径，审计带 `legacy=1` | `internal/relay/api.go`、`internal/relay/machine_ops.go` | 0.49.1 | 核心网页从 0.44 起通过预览确认。团队版、云版均停止调用后删除路由，返回 404 | 生产与团队版的 `machine.upgrade` 审计中 `legacy=1` 连续 14 天为 0 | relay 负责人（主持指派） | 0.51.0 |
| T-07 | 没有 `attemptId` 的旧 planned 名单可由新 relay 接手 | `internal/relay/upgrade_shutdown.go` | 0.49.1 | 0.49.1 部署后，等待旧名单结清或超过 24 小时 TTL；删除时只接受带 `attemptId` 与 `listSize` 的完整名单 | 生产库中 planned 且无 `attemptId` 的记录数为 0 | relay 负责人（主持指派） | 0.51.0 |
| T-08 | 托管观察发给电脑端的 `permissionKind` 固定为 `remote_shell`（`wire.WatchStart.PermissionKind`，`// compat:`）与 `session_watches.permission_kind` 列 | `wire/watch.go`、`internal/relay/watch.go` | 0.49.16 | 最低兼容版本：核心 0.49.15、0.51.0 的 daemon。最低支持的 daemon 已按档位类别判断后，删除字段、常量与存储列 | 生产在线机器中仍按 `allow_all` 名单判断的 daemon（0.49.15、0.51.0）台数为 0 | relay 负责人（主持指派） | 0.52.0 |
