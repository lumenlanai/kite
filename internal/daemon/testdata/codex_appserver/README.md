# codex app-server 回放帧库

`frames-<版本>.jsonl` 每行一帧：`name` 是用例里引用的名字，`from` 是来源录制，`msg` 是 codex app-server 发给客户端的原始 JSON-RPC 消息。

来源：2026-11-11 / 11-12 对真实 codex 0.167.0 / 0.161.0 的 `app-server --listen` 录下的协议流（本地模型桩、隔离 HOME、假密钥），终端用 `--remote` 挂在同一个 app-server 上。每帧逐字取自录制，只做了这几处替换：

- 线程、轮、发送编号、条目编号换成 `$THREAD`、`$TURN`、`$CLIENT`、`$ITEM`，由回放服务按用例填入；
- 请求编号统一写 0，回放时换成客户端这次请求的编号（服务端请求由回放服务按序编号）；
- 本机路径换成 `/work/…`，时刻字段在 11-12 新录的帧里写 0。

11-12 新录的帧（`from` 以 `v308/` 开头）：同步提问 `request.userInput` 与 `status.waitingOnUserInput`、异步提问（带选项 / 不带选项）的 `item/completed`、命令执行与自动压缩上下文的 `item/started|completed`、换模型的 `thread/settings/update.result` 与 `thread/settings/updated`（两个版本各录一份）。

`rollout-0.167.0-ask-approval.jsonl` 是同一次录制里 codex 写下的会话记录，只截了三轮：网页作答的同步提问、命令授权点「允许」、点「拒绝」；去掉了模型说明与开发者消息这类和投影无关的大字段，路径换成 `/work/…`。

`0.170.0` 帧来自同样隔离的本地模型桩录制，编号、路径与时刻已替换。该版本未录到 `thread/start` 的 `InvalidParams`，错误帧按 0.167.0 的 JSON-RPC 错误结构手配并标明来源。

用法见 `codex_appserver_replay_test.go` 与 `codex_proto_requests_test.go`。
