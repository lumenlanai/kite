# conv_parity 样本

契约 `contracts/conv-carrier-parity.json` 的对照回放用例读这里的真实录制样本，同一组四个用户动作（契约 `actions` 的 a1–a4）。样本只含脱敏后的对话内容，不含账号与家目录信息。

| 文件 | 承载 | 录制版本 |
|---|---|---|
| `antigravity-1.5.26-parity.jsonl` | ACP（Antigravity） | agy 1.5.26 |

## Antigravity 样本

- 录制：脚本直连 `agy acp`，工作目录是新建的空仓库（只提交了 `notes.md`，附件 `dot.png` 为 8×8 纯色 PNG）。
- 握手与云鸢一致：`clientCapabilities` 为 `{"fs":{"readTextFile":false,"writeTextFile":false},"terminal":false}`，智能体用默认深度档。
- `mcpServers` 为空：四个动作都不用云鸢工具，挂云鸢 MCP 要一个在跑的本机服务，录制不依赖它。
- 本次录制用 `session/set_mode` 把这一个会话置为 `auto`，不改任何全局设置；录制中没有出现审批请求。
- 四次 `session/prompt`：a1 为文字加一张图片（base64），a2、a4 为文字，a3 在第一段正文出现约 2 秒后发 `session/cancel`。
- 文件每行是下面三种之一：
  - `session/update` 通知；
  - `session/prompt` 的回复（只留 `stopReason`）；
  - 标记行：每次发 prompt 前 `{"kite_recording":"prompt","n":k}`，发取消前 `{"kite_recording":"cancel"}`。
- `initialize`、`session/new`、`session/set_mode` 的回复不进样本。

## 脱敏

脚本只在录制时使用，不进仓库。按字段白名单保留，名单外一律删除，不做「找到敏感词再替换」：

- 每行顶层只留 `jsonrpc`、`method`、`id`、`params`、`result` 与标记行的 `kite_recording`、`n`。
- `params` 只留 `sessionId`（换成 `00000000-0000-4000-8000-000000000001`）与 `update`。
- `update` 只留：
  - 公共：`sessionUpdate`、`content`；
  - 工具：`toolCallId`、`title`、`kind`、`status`、`locations[].{path,line}`、`rawInput`、`rawOutput`；
  - 计划：`entries[].{content,priority,status}`；
  - 设置与用量：`configOptions`、`used`、`size`；
  - 命令清单：`availableCommands[].name`（`description` 置空）；
  - 会话信息：`title` 置空。
- `content` 里只留 `type`、`text`、`mimeType`、`data`、`path`、`oldText`、`newText` 与嵌套的 `content`；图片块的 `data` 换成固定占位 `iVBORw0KGgo=`。
- `result` 只留 `stopReason`。
- 工作目录绝对路径换成 `/w/parity`，家目录换成 `/h`。路径可能被拆在相邻的正文块里，所以相邻的消息块先拼起来再替换，替换后保持原来的块数与分块位置。
- 检查：脱敏后下面这条必须零命中，命中了就把对应字段加进删除名单，不改检查规则：

  `grep -P -n -i '/home/|lgt|lumenlan|[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[a-z]{2,}|ya29\.|AIza|sk-|ghp_|github\.com' <样本>`
