package wire

import "strings"

// 能在对话里直接运行命令的家（终端里敲 `!` 的那条路）。逐家真机核实后才进表，表外的家一律不支持、不猜。
//
// 单一来源放在 wire：daemon 的投影要据它给对话加 conv.shell.v1，relay 要据它决定下发时认不认出命令，
// 两边必须是同一张表。
//
// Codex 的用户命令记录（user_shell）已能读出，但它的送达走协议而不是往终端写字节，
// 「怎么让 Codex 把这句当命令而不是当提问」还没有核实过的做法，所以暂不在表里。
var shellVendors = map[string]bool{
	"claude-code": true,
}

// ShellVendor 判定这一家是否支持在对话里直接运行命令。
func ShellVendor(vendor string) bool { return shellVendors[VendorOf(vendor)] }

// ShellCommandText：去掉开头空白后以 ! 开头、其后去空白非空、不含换行 → 回命令原文（去掉 ! 与首尾空白）。
// 空命令与多行命令不是命令。
func ShellCommandText(text string) (command string, ok bool) {
	if strings.ContainsAny(text, "\r\n") {
		return "", false
	}
	rest, found := strings.CutPrefix(strings.TrimSpace(text), "!")
	if !found {
		return "", false
	}
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return "", false
	}
	return rest, true
}
