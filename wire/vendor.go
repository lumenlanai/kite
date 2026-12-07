package wire

import "strings"

const CustomAgentLimit = 8

func ValidCustomAgentID(id string) bool {
	if len(id) != 9 || id[0] != 'c' {
		return false
	}
	for _, ch := range id[1:] {
		if !(ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9') {
			return false
		}
	}
	return true
}

// VendorOf 把 agent 实例名 / 别名映射到归一化的**厂商串**（vendor）。
//
// relay（机群按 vendor 聚合）、daemon（探测 / emit 的 Vendor 字段、Registry 选 Factory）
// 三方共用同一份映射，避免各处各写一份导致漂移（原 relay ws_daemon.go
// 与 daemon proc.go 各有一份副本，已下沉到此）。
//
// 入参既接受实例别名（claude / codex / opencode）也接受规范厂商串（claude-code / …），
// 都归一到规范厂商串；未知值原样返回（诚实可见，不静默吞成 claude）。
//
// 别名 → 厂商串的登记收敛到 SupportedVendors 单一真相源，此处只做查表。
func VendorOf(agent string) string {
	if v, ok := aliasToVendor[strings.ToLower(strings.TrimSpace(agent))]; ok {
		return v
	}
	return agent
}
