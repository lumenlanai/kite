package daemon

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/lumenlanai/kite/daemon/daemontest/assertions"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// 等待工具下线（W5）：本机 MCP 不再列出它；照旧按名字调用的就地拿到指向推送的结构化原因，不转给 relay、不阻塞；
// 命令行 wait-events 立即以退出码 2 结束并说明改由推送。
func TestWaitEventsRetiredLocally(t *testing.T) {
	delegate := &mockDelegate{actionResp: wire.ActionToolResponse{Status: wire.ActionToolStatusOK, Data: json.RawMessage(`{}`)}}
	server := newMCPServer(delegate, nil)
	ctx := withMCPSessionID(t.Context(), "s-retired")
	warmRemoteCatalog(server, ctx)
	for _, profile := range []string{"", wire.ToolProfileLead} {
		data, ok := server.handleMessage(withMCPToolProfile(ctx, profile), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
		var listed struct{ Result struct{ Tools []mcpTool } }
		assertions.Want(t, ok && json.Unmarshal(data, &listed) == nil && len(listed.Result.Tools) > 0, "tools/list %q: %s", profile, data)
		for _, tool := range listed.Result.Tools {
			assertions.Want(t, tool.Name != sessiontools.WaitEvents, "profile %q still lists %s", profile, tool.Name)
		}
	}
	before := delegate.actionCalls
	params, _ := json.Marshal(toolCallParams{Name: sessiontools.WaitEvents, Arguments: json.RawMessage(`{"wait_seconds":540}`)})
	raw, _ := json.Marshal(rpcRequest{JSONRPC: "2.0", ID: json.RawMessage("2"), Method: "tools/call", Params: params})
	reply, ok := server.handleMessage(ctx, raw)
	var rpc struct {
		Result struct {
			IsError           bool           `json:"isError"`
			StructuredContent map[string]any `json:"structuredContent"`
		}
	}
	assertions.Want(t, ok && json.Unmarshal(reply, &rpc) == nil && rpc.Result.IsError && rpc.Result.StructuredContent["error"] == sessiontools.ErrToolRetired &&
		rpc.Result.StructuredContent["replacedBy"] == "push" && delegate.actionCalls == before, "retired call: %s", reply)

	var stdout, stderr bytes.Buffer
	code := runWaitEvents([]string{"--cursor", "0"}, &stdout, &stderr)
	assertions.Want(t, code == waitExitRetired && stdout.Len() == 0 && stderr.Len() > 0, "wait-events exit=%d stdout=%q stderr=%q", code, &stdout, &stderr)
}
