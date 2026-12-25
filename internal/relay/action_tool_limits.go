package relay

import (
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
