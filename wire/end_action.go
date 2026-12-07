package wire

// CapEndActionTool 表示 daemon 给有人在看的会话注入的本地 MCP 里有 end_action。
//
// 行动页「请主对话写收尾记录」要往主对话里送一段话，请它写好后调 end_action 交回来。
// 旧 daemon 上的主对话看不到这个工具，送过去它也答不了——relay 据此把这个选项置灰并说明原因，
// 不送一个注定没有回音的请求。
const CapEndActionTool = "session.end-action-tool"
