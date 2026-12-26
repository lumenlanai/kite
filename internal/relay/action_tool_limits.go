package relay

import (
	"encoding/json"
	"io"

	"github.com/gin-gonic/gin"

	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// How large the arguments of one tool call may be.
func maxActionToolArgumentBytes(method string) int {
	if method == sessiontools.Send || method == sessiontools.Input || method == sessiontools.Resume || method == sessiontools.Start {
		// 16000 Unicode characters can exceed 64 KiB when JSON uses escaped text.
		return 400 << 10
	}

	if method == sessiontools.SaveFlow {
		// A flow carries its scripts, so it is bounded as the web request is.
		return flowBodyMax
	}
	if method == actionMethodSubmitWorkReport {
		return maxSubmitWorkReportArgumentBytes
	}
	// 行动档案工具（牵线 J3）：content ≤ 512 KB 加信封；大文件的分块（内部方法）每块 base64 后约 256 KB。
	if sessiontools.DossierToolForMethod(method) != "" {
		return dossierArgMaxBytes
	}
	if method == sessiontools.MethodPutActionDocChunk {
		return 300 << 10
	}
	return 64 << 10
}

// readSessionMCPBody reads one /v1/mcp request, or answers that it is too large.
// 本组之外的调用仍是 64 KB，解析出工具名后再核；这里只放行动档案工具
// （content ≤ 512 KB）的信封上限，带脚本的流程另有自己的上限。
func readSessionMCPBody(c *gin.Context) ([]byte, bool) {
	raw, err := io.ReadAll(io.LimitReader(c.Request.Body, flowBodyMax+1))
	limit := dossierArgMaxBytes
	if len(raw) > limit {
		var named struct{ Params struct{ Name string } }
		if json.Unmarshal(raw, &named) == nil && named.Params.Name == sessiontools.SaveFlow {
			limit = flowBodyMax
		}
	}
	if err != nil || len(raw) > limit {
		c.JSON(413, gin.H{"error": "request_too_large"})
		return nil, false
	}
	return raw, true
}
