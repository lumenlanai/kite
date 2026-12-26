---
name: release
description: 写发布步骤和验收环境步骤，预览花费，请用户确认后运行，停下时按原因处理。发布版本或开验收环境前先读。
---

# 发布使用规范

一份流程写明一个产品怎么发布（`kind: "release"`），或怎么开一个验收环境（`kind: "environment"`）。界面和智能体读的是同一份数据。用户想自己看，用 `kite_open_app`（`name: "release"`）取地址交给用户。

## 走法

1. `kite_list_flows` 看有没有现成的；有就用 `kite_get_flow` 读当前版本。
2. 没有或要改，按下面的示例写好，用 `kite_save_flow` 保存。`app` 填 `"release"`；新流程不带 `flowId`；改现有流程带 `flowId`、`baseVersion` 和完整的 `definition`。回包带和上一版的差异。
3. `kite_preview_flow_run`，带 `flowId` 和 `inputs`。
4. 没有阻塞项时用 `kite_request_flow_run`，原样带预览的 `version`、`planDigest`、同一份 `inputs` 和一个幂等键。
5. 回 `awaiting_approval` 是等用户确认；回 `running` 是按用户事先给的授权开始了。
6. 请求之后结束本轮。不轮询，不换幂等键重发：停下、失败、成功都会通知到发起请求的对话。网络中断时用原来的键重发，拿到的是同一次运行。
7. 收到通知后用 `kite_get_flow_run` 读状态、原因和日志，按 `actions` 里列出的动作处理。

插件名、工具名和参数用 `kite_list_ops_tools` 查，不凭记忆写。

## 写法

- 版本输入只有一项（`role: "version"`），`pattern` 写严格：数字开头，只用小写字母、数字、`.` 和 `-`。
- 值只能是字面量、`{"$input": "输入名"}`、`{"$from": "步骤.字段"}`、`{"$join": [...]}`；`$join` 只拼字面量和输入。没有条件和循环。
- 步骤种类：`tool` 调插件工具，`entry` 在电脑上跑登记过的脚本，`check` 读到预期值才继续，`hold` 停留给人用，`confirm` 等用户点头。`confirm`、`hold` 只能放在 `steps`。
- 花钱的步骤写 `cap`；按时计费的再写 `maxMinutes`，并把 `{"$releaseAt": true}` 传给工具的到时释放参数。
- 删除的步骤写 `deletes: {kinds, max}`。新建了东西的步骤，`always`（发布流程也可放在 `undo`）里要有删它的步骤。
- 需要确认的步骤最多 12 个。
- 密码、密钥不写进流程和脚本。
- 验收环境的停留步骤用 `hold.address` 写可以打开的公网 https 地址，只能是字面量、`$input` 或 `$join`，一份流程一处。停留开始后从运行的 `address` 读，开始收尾就没有了。
- `onFail`：`pause`（默认，停下等处理）、`undo`（退回）、`finish`（收尾后结束）。

### 脚本步骤

- `args` 里必须写 `version`，按脚本认的形式拼，例如 `{"$join": ["v", {"$input": "version"}]}`。
- `script` 写仓库里的路径、40 位提交号和脚本内容的 SHA-256；保存时在 `scripts` 里按路径附上正文。
- 脚本入口要用户在那台电脑上登记，电脑须是 Linux。
- 退出码：`0` 成功；`1` 已自行退回，记失败；`2` 需要人处理；`3` 条件不满足，没有改动；`4` 被限流，按 `retry` 重试。

## 示例：验收环境

费用最多 ¥5，开机步骤的 `maxMinutes` 在 35 到 180 之间，不能有脚本步骤。改过的东西在 `always` 里用同一个工具改回。插件名、域名和占位地址换成用户自己的。

```json
{"schema":1,"product":{"id":"shop","name":"Shop"},"kind":"environment",
"inputs":[{"id":"version","label":{"zh":"候选版本","en":"Candidate"},"role":"version","pattern":"\\d+\\.\\d+\\.\\d+-rc\\d+"}],
"limits":{"cost":{"amountMinor":500,"currency":"CNY"},"minutes":200},
"preflight":[{"id":"candidate","label":{"zh":"候选版本已发布","en":"Candidate is published"},"check":{"tool":{"plugin":"example","name":"get_status","args":{"version":{"$input":"version"}}},"path":"published","equals":true}}],
"steps":[
{"id":"boot","label":{"zh":"开机","en":"Start the server"},"kind":"tool","timeoutSec":600,"onFail":"finish","tool":{"plugin":"example","name":"create_server","args":{"name":{"$join":["staging-",{"$input":"version"}]},"region":"region-a","instanceType":"large-4c8g","image":"img_replace","diskGiB":40,"bandwidthMbps":1,"spot":{"strategy":"SpotWithPriceLimit","priceLimit":0.6,"durationHours":0,"interruption":"Terminate"},"publicIp":"ephemeral","ingress":"cloudflare-https","userData":{"$join":["#!/bin/sh\necho ",{"$input":"version"}," > /etc/app/candidate\n"]},"autoReleaseAt":{"$releaseAt":true}},"cap":{"amountMinor":500,"currency":"CNY"},"maxMinutes":180}},
{"id":"point","label":{"zh":"域名指向新机器","en":"Point the domain"},"kind":"tool","timeoutSec":60,"onFail":"finish","tool":{"plugin":"example","name":"set_record","args":{"name":"staging.example.com","value":{"$from":"boot.publicIp"}}}},
{"id":"ready","label":{"zh":"等候选版本部署好","en":"Wait for the deployment"},"kind":"check","timeoutSec":2700,"onFail":"finish","check":{"tool":{"plugin":"example","name":"get_status","args":{"version":{"$input":"version"}}},"path":"version","equals":{"$input":"version"},"everySec":20,"failOn":{"path":"state","in":["failed"]}}},
{"id":"use","label":{"zh":"可以验收","en":"Ready to use"},"kind":"hold","timeoutSec":10800,"hold":{"maxMinutes":150,"address":"https://staging.example.com"}}],
"undo":[],
"always":[
{"id":"restore","label":{"zh":"域名指回占位地址","en":"Restore the domain"},"kind":"tool","timeoutSec":60,"tool":{"plugin":"example","name":"set_record","args":{"name":"staging.example.com","value":"192.0.2.1"}}},
{"id":"restored","label":{"zh":"确认已指回占位地址","en":"Check the domain is restored"},"kind":"check","timeoutSec":120,"check":{"tool":{"plugin":"example","name":"get_record","args":{"name":"staging.example.com"}},"path":"value","equals":"192.0.2.1","everySec":30}},
{"id":"release","label":{"zh":"释放机器","en":"Delete the server"},"kind":"tool","timeoutSec":300,"tool":{"plugin":"example","name":"release_server","args":{"id":{"$from":"boot.id"}},"deletes":{"kinds":["server"],"max":1}}}]}
```

## 从产品仓生成验收环境

读产品仓的 `.kite/test-env.json`，按上面的示例生成流程。缺字段就问用户，不猜。

| 字段 | 写到哪里 |
|---|---|
| `region`、`spec`、`image`、`bandwidthMbps` | 开机参数里的地区、规格与磁盘、镜像、带宽 |
| `boot` | 开机参数 `userData` 的启动脚本。只能引用候选标签（`$join` 里接 `{"$input":"version"}`），不放密钥 |
| `host` | 域名步骤改的记录；`hold.address` 写 `https://` 加它 |
| `placeholder` | `always` 里改回的值，检查步骤读到它才算改回 |
| `ready` | 就绪检查：`path` 是 `host` 上的状态地址，`field` 是要等于候选标签的字段，`failOn` 原样写进 `check.failOn`。版本和结果分开记录时，`failOn` 要列全失败的结果 |
| `accounts` | 验收账号在保险箱里的条目名，告诉用户去取；不写进流程 |

固定做法：

- 竞价开机并写出价上限 `spot.priceLimit`：先向插件询价，取当前价与按量价之间；被收回即释放。
- 用随机器释放的公网 IP，不用弹性 IP。只开网站入口，不放行登录端口，不建登录密钥。
- 部署失败立即收尾关机（开机之后的步骤都写 `onFail: "finish"`），不留着排查。原因从状态地址读。
- 就绪检查的 `timeoutSec` 写 2700，慢的机器部署会超过 15 分钟。
- 验收完用 `end_hold` 提前关。

## 示例：发布

`machine`、`entry`、`commit`、`sha256` 换成实际的值。

```json
{"schema":1,"product":{"id":"shop","name":"Shop"},"kind":"release",
"inputs":[{"id":"version","label":{"zh":"版本","en":"Version"},"role":"version","pattern":"\\d+\\.\\d+\\.\\d+"}],
"limits":{"cost":{"amountMinor":0,"currency":"CNY"},"minutes":90},
"preflight":[{"id":"candidate","label":{"zh":"安装包已备好","en":"Build is ready"},"check":{"url":"https://downloads.example.com/latest.json","path":"candidate","equals":{"$input":"version"}}}],
"steps":[
{"id":"approve","label":{"zh":"开始上线前确认","en":"Confirm before going live"},"kind":"confirm","timeoutSec":3600},
{"id":"deploy","label":{"zh":"上线","en":"Deploy"},"kind":"entry","timeoutSec":1800,"entry":{"machine":"m_replace","entry":"shop","mode":"deploy","args":{"version":{"$join":["v",{"$input":"version"}]}},"script":{"path":"scripts/release.sh","commit":"0000000000000000000000000000000000000000","sha256":"0000000000000000000000000000000000000000000000000000000000000000"}}},
{"id":"live","label":{"zh":"确认新版本已上线","en":"Check the new version is live"},"kind":"check","timeoutSec":900,"check":{"url":"https://shop.example.com/version","path":"version","equals":{"$input":"version"},"everySec":20}}],
"undo":[],"always":[]}
```

## 预览怎么读

- `blockers` 非空就不能请求。每项带步骤、原因和 `next`：去安装或连接插件、让电脑上线、登记脚本入口、改权限、改流程或换规格等。能改流程解决的自己改，其余把原因和下一步告诉用户。
- `cap` 是这次最多花多少、机器最晚多久关；`asks` 是确认卡上要列的动作；`diff` 是和上次成功版本的差别；`releasedBefore` 表示这个版本发过了，先问用户。
- `flow_run_active`：同一产品同一用途已有一次在进行，读那一次，不另开。

## 停下的原因

| 原因 | 怎么办 |
|---|---|
| `step_failed`、`step_timed_out`、`check_mismatch` | 读日志。外部原因且 `actions` 里有 `retry` 就重试；流程或脚本有错就 `stop`，存新版本，重新预览和请求 |
| `result_unknown` | 只有用户能判定有没有生效。花钱的步骤结果不明时不能重做，只能停止或请求退回 |
| `over_budget`、`price_unknown` | 停止，换规格或地区后存新版本 |
| `plugin_changed`、`needs_person` | 请用户在网页打开这次运行处理 |
| `dependency_blocked`、`machine_offline`、`policy_denied` | 请用户连接插件、让电脑上线或改权限，之后 `resume` |
| `script_mismatch` | 按仓库里实际的脚本更新提交号和摘要，存新版本 |
| `target_not_owned` | 要删的不是这次新建的，引擎不会删。告诉用户 |
| `resource_lost` | 机器被收回，这次会收尾结束；需要就重新请求 |
| `by_user` | 用户暂停的，不自己继续 |
| `vendor_unreachable`、`release_overdue` | 请用户到云服务控制台核对 |

运行中不能换流程版本；要改流程，先结束这一次，再用新版本重新请求。

## 控制

`kite_control_flow_run` 带 `runId`、`action` 和读到的 `rev`（填 `expectedRev`）。

- `pause`、`resume`、`stop`、`retry`。
- `end_hold`：验收完就提前关掉环境，不等到时。
- `request_undo`：提出退回，由用户确认。
- 回 `flow_rev_conflict`：按回包的 `rev` 和 `actions` 重新判断。

## 必须等用户的事

确认运行、答流程里的确认步骤、判定结果不明、同意退回、设置自动开始，都只能用户本人在网页上做，没有对应工具。收到 `flow_user_only` 就停下，请用户去网页处理，不要用 `stop` 之类的动作代替。

## 手工放行

流程之外自己加的东西（放行的端口、登录密钥、临时域名记录）引擎不知道，也不会收。自己加的自己删，结束前逐项核对。
