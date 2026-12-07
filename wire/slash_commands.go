package wire

import (
	"slices"
	"strings"
	"unicode"
)

// 已真机核实过的斜杠命令表。只有列在这里、且首词完全一致的单行命令才算「命令」；
// 没核实过的家 / 命令一律照普通消息走（开轮、等原生记录配对）。
//
// 单一来源放在 wire：relay 要在下发前决定「不签发轮次标记」，daemon 要决定「不开轮、按回显确认」，
// 两边必须用同一张表；表里没有的名字不得靠猜测进表（M3：每个名字先有真机证据）。
var verifiedSlashCommands = map[string][]string{
	// Codex 的 /plan 由 TestRealCLICodexTextAnswerWithOptions（真机）核实：写入后不产生一轮对话。
	"codex": {"plan"},
	// Claude Code 2.1.332 的真实回放确认这两条执行后会回到空输入框。
	"claude-code": {"compact", "context"},
}

// VerifiedSlashCommands returns a copy of the commands verified for vendor.
func VerifiedSlashCommands(vendor string) []string {
	return slices.Clone(verifiedSlashCommands[VendorOf(vendor)])
}

// VerifiedSlashCommand 判定这条正文是不是该家已核实的斜杠命令：
// 单行、以 / 开头、首词（去掉参数后）在表里。
func VerifiedSlashCommand(vendor, text string) bool {
	name, _, ok := ParseSlashCommand(text)
	return ok && slices.Contains(verifiedSlashCommands[VendorOf(vendor)], name)
}

// ParseSlashCommand splits a single-line slash command and preserves its argument text.
func ParseSlashCommand(text string) (name, args string, ok bool) {
	if strings.ContainsAny(text, "\r\n") {
		return "", "", false
	}
	command, ok := strings.CutPrefix(strings.TrimLeftFunc(text, unicode.IsSpace), "/")
	if !ok {
		return "", "", false
	}
	const separators = " \t\u3000\u00a0"
	name = command
	if end := strings.IndexAny(command, separators); end >= 0 {
		name, args = command[:end], strings.TrimLeft(command[end:], separators)
	}
	if name == "" {
		return "", "", false
	}
	for i, c := range name {
		letter := 'A' <= c && c <= 'Z' || 'a' <= c && c <= 'z'
		if !letter && (i == 0 || !('0' <= c && c <= '9' || c == '_' || c == '-')) {
			return "", "", false
		}
	}
	return name, args, true
}
