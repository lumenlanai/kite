package relay

import (
	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/textx"
)

// validate.go —— 沙箱外 API 输入形状校验。
//
// 注：路径穿越的**真沙箱在 daemon**（resolveInWorkspace 防 ../ / 绝对 / symlink，files.go 注释）；
// relay 侧只做「形状闸」——长度上限 + 禁裸控制符 + id 字符集 + 白名单枚举，挡明显畸形 / 注入输入，
// **不替代 daemon 沙箱、不改既有 owner/scope 守门语义**（只在守门前加一道形状校验，不过即诚实回错）。

const (
	maxIDLen   = ext.MaxIDLen // 一般标识符上限（与 VARCHAR(191) 列宽对齐）
	maxPathLen = 4096         // 路径上限（PATH_MAX 量级）
)

// validMachineID 报告 s 是合法 machine id 形状：^[A-Za-z0-9_-]{1,64}$。
// machine id 由 relay 生成（"m_"+uuid）或 daemon 上报，字符集收敛、不含路径/控制符。
func validMachineID(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if !(r == '-' || r == '_' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')) {
			return false
		}
	}
	return true
}

// validRelPath 报告路径形状合法（长度上限 + 禁控制符）。语义沙箱在 daemon，relay 只挡畸形。
func validRelPath(s string) bool {
	return textx.Bounded(s, maxPathLen)
}
