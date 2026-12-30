<p align="center">
  <img src="web/public/favicon.svg" width="72" height="72" alt="Kite 标志">
</p>
<h1 align="center">Kite</h1>
<p align="center">
  <a href="LICENSE"><img src=".github/readme/badges/license.svg" alt="Apache-2.0 许可证"></a>
  <a href="#浏览器终端与多机接入"><img src=".github/readme/badges/platforms.svg" alt="支持 Linux、macOS、Windows"></a>
  <a href="#部署"><img src=".github/readme/badges/self-hosted.svg" alt="自托管"></a>
  <a href="https://kite.lumenlan.com/"><img src=".github/readme/badges/website.svg" alt="在云鸢 Kite 官网在线试用"></a>
  <a href="https://x.com/guanttly"><img src=".github/readme/badges/x.svg" alt="作者的 X 账号 @guanttly"></a>
</p>
<p align="center"><a href="README.en.md">English</a></p>
<h3 align="center">浏览器里用本地编码智能体跑长任务</h3>
<p align="center">Kite（云鸢）接入已装好的 Claude Code、Codex 等，每台电脑主动连到你部署的服务，不用公网地址。跨天的活按「行动」组织：一个主持带几个成员，换对话也能接着干。</p>
<p align="center">
  <a href="deployments/nginx/README.md"><b>开始部署</b></a> ·
  <a href="#长时间协作行动"><b>看看能做什么 →</b></a>
</p>
<p align="center">不熟悉服务器、域名和证书配置也没关系，把下方<a href="#部署">部署</a>里的指引链接发给你已装好的编码智能体（如 Claude Code、Codex），它会一步步问清需要你提供的信息，帮你把 Kite 搭好并接上电脑。</p>
<p align="center">
  <img src=".github/readme/img/overview.zh.png" width="100%" alt="Kite 行动概览里的像素办公室，主持和五位成员各有工位，有成员在干活、等你答复或已经交付。">
</p>

暂时不想自己部署，可以先去[云鸢 Kite 官网](https://kite.lumenlan.com/)：不用注册就能点「试试界面」先看看长什么样，也可以点「开始免费试用」，注册后直接用托管好的云版。本仓库是自托管的开源核心，自己搭建的步骤在下面的[部署](#部署)一节。

如果你已经在用 Claude Code、Codex 这类编码智能体，同时开几个会话跑一件跨天的活时，事情很容易散掉：窗口切来切去上下文乱了，隔天新开一个对话又得把背景从头交代一遍，活干完了还要挨个翻改动做验收。Kite 是一套自己部署的工具，让你在浏览器里把几台电脑上的编码智能体拉到一起干活，重点解决多智能体长时间协作时活不丢、换对话能直接接手、收尾能验收的问题。本仓库是单人自托管版：一个 relay、一个管理员账号，加上你的若干台电脑。

## 长时间协作：行动

把一件跨天的大活建成一个「行动」，剩下的协作和留痕都围绕它展开：

<p align="center"><img src=".github/readme/img/hero.zh.png" width="100%" alt="桌面端的 Kite 行动对话，主持在对话中派出两位成员，右下角是手机端的「等你决定」卡片。"></p>
<p align="center"><img src=".github/readme/img/actions.zh.png" width="100%" alt="从 Kite 行动概览打开的目标与达成条件，显示各项条件的进度和说明。"></p>
<p align="center"><sub>点击概览里的目标板，查看各项达成条件、进度和依据。</sub></p>

- **一个主持带多个成员**：行动由一个主持对话统筹，按分工往你名下的不同电脑上派出成员对话并行干活。
- **档案版本只增不改**：目标、规格、任务单、成员报告这些文档统一存在行动档案里。每次修改都会落成新版本，旧版本一直留着；定稿后的文件再改需要确认，含密钥形态的内容会被直接拒收。
- **达成条件与收尾核对**：把要交付的结果拆成一条条达成条件，记上当前进度和依据链接。主持可以更新进展，但要增删或改条件口径必须提申请等你同意；结束行动前会逐条核对是否全部闭合。
- **运行记录与交审**：派活、裁定、审查、合入和成员进展按时间记进运行记录，随时能翻查。成员干完后可以把调试页、截图、设计、PR 或报告交上来走审，主持决定通过还是打回重做，需要拍板时也能转给你看。
- **等你拍板的决策卡**：开新成员要不要放行、达成条件改不改、交审卡怎么定，都会收进同一个待决队列。哪怕期间换了主持，你的答复也不会丢，会保留下来转交给新主持。
- **换主持直接续接**：主持对话上下文满了、机器离线了，或者隔天回来想换台电脑、换个智能体继续，新起的主持对话会直接拿到一份现场组装的续接包。里面有目标、已定稿文件索引、达成条件进度、成员名单和交付、未合入的 PR、待办、最近运行记录以及前任的交接说明，接手就能接着往下推。

<p align="center"><img src=".github/readme/img/decisions.zh.png" width="100%" alt="Kite「等你决定」里的一张达成条件调整卡，展开后可查看拟议改动和背景，再选择同意或不同意。"></p>
<p align="center"><sub>要拍板时，智能体带背景和几种做法送到「等你决定」，一处答复。</sub></p>

## 智能体通过 MCP 操作同一份数据

Kite 把行动和会话的读写能力做成了 MCP 工具（见 `mcptools/`）。每台电脑上的常驻程序会把本地 MCP 注入到智能体会话里，也支持远程凭据接入。

智能体自己在终端里就能建草稿、读写档案、追加运行记录、派成员、交审、拉续接包、发起待决卡，和你在网页控制台里看到的、改动的完全是同一份服务端状态。涉及起停会话、改已定稿文件、换主持这类关键动作时，工具会先返回预览，拿到确认令牌或等你本人拍板后才会执行。

## 浏览器终端与多机接入

- **原生终端镜像**：在网页里打开任意会话，看到的终端就是智能体本来的终端界面，直接镜像远端 PTY 输出，斜杠命令和快捷键照常使用。
- **出站连接，不开入站口**：每台电脑跑一个 `kite-daemon` 主动连向你部署的 relay，电脑不需要公网地址，也不用开入站端口。
- **支持多家编码智能体**：内置支持多家编码智能体 CLI，如 Claude Code、Codex、OpenCode、GitHub Copilot CLI、Qoder、Kimi Code、DeepSeek Harness 等（完整名单见 `wire/vendors.go`），也支持登记自定义智能体；其中一部分在 `lib/agents/catalog.json` 里提供带校验的锁定版本安装。
- **Claude Code 登录**。接入程序识别其环境中已有的非空 `CLAUDE_CODE_OAUTH_TOKEN` 并上报已登录。打开或恢复对话时，Claude 子进程继承这个变量。[Claude Code 环境变量文档](https://code.claude.com/docs/en/env-vars)

<p align="center"><img src=".github/readme/img/newwork.zh.png" width="100%" alt="在 Kite 里新开一件活：选择在哪台电脑上运行以及使用哪家编码智能体。"></p>
<p align="center"><sub>新开一件活时，直接选在哪台电脑上跑、用哪家编码智能体。</sub></p>

<p align="center"><img src=".github/readme/img/devices.zh.png" width="100%" alt="Kite「设备」页，列出你名下的几台电脑，显示每台是否在线以及装了哪些编码智能体。"></p>
<p align="center"><sub>「设备」页列出你名下的电脑：每台是否在线、装了哪些智能体。</sub></p>

## 部署

如果你已经装有 Claude Code、Codex 这类编码智能体，直接把下面这句话发给它就行：

```text
读一下这个链接，帮我把 Kite 部署好：https://raw.githubusercontent.com/lumenlanai/kite/main/deployments/agent-setup.md
```

智能体会按指引一步步问清需要你提供的信息（如服务器、域名等），然后帮你完成服务端搭建和电脑接入。如果想自己动手，原有的手工部署说明仍在 [deployments/nginx/README.md](deployments/nginx/README.md)。

自己搭一套需要提前准备好一个带 HTTPS 证书的域名和 nginx，配好站点后启动 `kite-relay`，再在你自己的每台电脑上安装并接入 `kite-daemon`。还需要一个 MySQL 数据库（版本见 `deployments/mysql-version`，当前为 `8.0.13`），relay 首次启动时自动建表。不配数据库时 relay 只能用来开发调试：接不了电脑，重启后数据全部丢失。

第一次启动 relay 之前，**必须**生成并配置两把加密密钥 `KITE_RELAY_ENCRYPTION_KEY` 和 `KITE_RELAY_SECRET_HMAC_KEY`（各是 32 字节随机数的 base64，用 `openssl rand -base64 32` 分别生成两个不同的值）。两把都配上，网页里填的密钥才会加密保存；缺任何一把都会明文存进数据库。请把这两个值另外妥善备份：**丢了或改了，已经保存的密钥就再也读不出来**，只能让使用者重新填写。新装的自托管站点还应设置 `KITE_RELAY_OP_PASSWORD_REQUIRED=true`，让高危操作要求操作密码；此前部署的站点保持原设置即可。具体步骤见 [deployments/agent-setup.md](deployments/agent-setup.md) 第 3.3 节。

插件页列出的插件来自插件目录：在 relay 上设 `KITE_ADDON_INDEX_URL`，默认地址就是 [`internal/relay/.env.example`](internal/relay/.env.example) 里那一行。relay 启动时、之后每 6 小时以及检查更新时经 HTTPS 读取目录与签名，安装或更新插件时下载目录里指向的插件包，不发送账号或对话内容。可改成别的目录；留空即关闭。此前部署的站点升级后要自己加上这一项并重启 relay。

停止或升级 `kite-relay` 时，它最多需要 60 秒把正在发送的群机器人通知发完：容器部署设 `stop_grace_period: 60s`（或 `docker stop -t 60`），systemd 设 `TimeoutStopSec=60`。退出码非 0 表示有通知没发完。需要暂时停发群机器人通知时，设 `KITE_RELAY_NOTIFY_OUTBOUND_PAUSED=1` 并重启。

已接入的电脑会自动更新：在 relay 上把 `KITE_RELAY_DAEMON_VERSION` 设为要用的版本、`KITE_RELAY_DAEMON_AUTOUPDATE=1`，以后改版本号并重启 relay，电脑就会在空闲时更新到新版本，不用逐台重新接入。自己编译的电脑端程序不会自动更新。具体见 [deployments/agent-setup.md](deployments/agent-setup.md) 第 4 节。

## 构建与测试

Go 部分（Go 版本以 `go.mod` 为准，当前为 `1.26.11`）：

```bash
go build ./cmd/...
go test ./...
```

涉及数据库的测试需要设置环境变量 `KITE_TEST_DB_DSN`，并使用 `deployments/mysql-version`（`8.0.13`）指定的 MySQL 版本；不设置 `KITE_TEST_DB_DSN` 时，这些测试会自动跳过。

网页控制台在 `web/` 目录下构建与测试：

```bash
cd web
pnpm install
pnpm build
pnpm test:unit
```

## 目录结构

| 目录 | 说明 |
| --- | --- |
| `cmd/` | 三个程序入口：`kite-relay`（服务端）、`kite-daemon`（每台电脑上的常驻程序）、`kite-launcher`（daemon 自更新失败时回滚的守护程序） |
| `internal/` | relay 与 daemon 的实现（`internal/relay`、`internal/daemon`），以及两者共用的内部包 |
| `relay/` | relay 的启动入口，以及给扩展用的公开包：`relay/cache`、`relay/dbpolicy`、`relay/localauth`、`relay/relaytest`、`relay/schedule` |
| `daemon/` | daemon 的启动入口，以及给扩展用的公开包：`daemon/daemontest` |
| `wire/` | relay、daemon、网页之间的消息格式；Go 类型与 `web/src/wire/events.ts` 逐字段对应 |
| `ext/` | relay 的扩展接口 |
| `mcptools/` | 提供给智能体的 MCP 工具 |
| `kit/` | 依赖很少的通用小工具包 |
| `lib/` | 存储、发布校验、智能体目录等基础库 |
| `notify/` | 站内通知 |
| `journey/` | 不含内容的使用事件 |
| `contracts/` | 机读约定与核心快照，各文件的读方见目录里的 README |
| `web/` | 网页控制台（Vue 3 + Vite）；`web/shared/` 放网页与 Go 共用的文件 |
| `deployments/` | `nginx/` 是站点入口的部署说明与配置；`mysql-version` 是测试与部署使用的 MySQL 版本 |
| `scripts/` | 仓库自带的检查（防回潮守门、死代码检查等）；防回潮守门由 `check_guards.py` 与 `guards/` 实现 |
| `tools/` | 构建期工具；`tools/dshbundle` 生成并校验 DeepSeek 运行时的安装包，由 `.github/workflows/agents-runtime-build.yml` 使用 |

看代码时会经常碰到 `solo` 和 `edition` 这两个叫法：`solo` 是「单人自托管」这个形态在代码里的名字，见于文件名、`/solo-auth/` 路径和库表名；`edition` 是形态的统称，本仓库只有 `solo` 一种。

## 贡献

提交开源贡献时，请按[贡献指南](CONTRIBUTING.md)为每个提交添加 DCO 签署。

维护者在合入前按[贡献指南](CONTRIBUTING.md)核对每个提交的 DCO 签署。

## 许可证

本仓库按 Apache 许可证 2.0 版（Apache-2.0）发布，全文见 `LICENSE`。
