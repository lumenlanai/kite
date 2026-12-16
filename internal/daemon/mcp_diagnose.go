package daemon

import sessiontools "github.com/lumenlanai/kite/mcptools"

const toolDiagnoseDaemon = "kite_diagnose_daemon"

func diagnoseDaemonTool() mcpTool {
	return mcpTool{
		Name:        toolDiagnoseDaemon,
		Annotations: sessiontools.ReadOnly(),
		Description: "本机守护进程卡顿或掉线时，生成一份本机诊断文件，返回文件位置和关键数字。只在这台电脑上，不上传。",
		InputSchema: map[string]any{
			"type":                 "object",
			"properties":           map[string]any{},
			"additionalProperties": false,
		},
	}
}

type diagToolResponse struct {
	*diagSummary
	Path     string `json:"path"`
	Accepted bool   `json:"accepted,omitempty"`
}

func callDiagnoseDaemon() toolResult {
	path, sum, accepted, err := requestDiag("mcp")
	if err != nil {
		return textResult("生成本机诊断失败："+err.Error(), true)
	}
	if accepted {
		out := textResult("已受理："+path, false)
		out.StructuredContent = diagToolResponse{Path: path, Accepted: true}
		return out
	}
	out := textResult("本机诊断文件已生成："+path, false)
	out.StructuredContent = diagToolResponse{Path: path, diagSummary: &sum}
	return out
}
