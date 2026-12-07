package relay

import (
	"strings"
)

// remote_daemon_guard.go —— 远程命令里「停止 / 重启云鸢接入程序」的拦截。
//
// 2026-11-09 的事故里，智能体照 preview_machine_restart 的旧提示，经 run_remote_shell 在目标机上执行了
// `systemctl --user restart kite-daemon`，把正在关停的接入程序连同两个会话一起带走。工具面已经把裸命令
// 撤掉了；这里再挡一道，让「照着旧提示误操作」也走不通。
//
// 它只拦 daemon 控制，`systemctl status` / `journalctl -u kite-daemon` 这类只读排查照常放行。
// **它不是安全边界**：换个写法（脚本、别名、编码）能绕过；拦截的意义是让误操作停在门口，不是防人。

// systemctlDaemonVerbs 是会把服务停掉 / 重启的 systemctl 动作。
var systemctlDaemonVerbs = map[string]bool{
	"stop": true, "restart": true, "kill": true, "try-restart": true,
	"reload-or-restart": true, "force-reload": true,
}

// launchctlDaemonVerbs 是会让 launchd 作业停下 / 卸载的 launchctl 动作。
var launchctlDaemonVerbs = map[string]bool{
	"kickstart": true, "bootout": true, "stop": true, "kill": true,
	"unload": true, "remove": true,
}

// isDaemonControlCommand 判断一条远程命令是否会停止或重启本机的云鸢接入程序。
// cmd 是命令原文；argv 是同一个动作的结构化参数（有就一起看，没有传 nil）。
func isDaemonControlCommand(cmd string, argv []string) bool {
	parts := make([]string, 0, len(argv)+1)
	parts = append(parts, cmd)
	parts = append(parts, argv...)
	normalized := normalizeDaemonGuardCommand(strings.Join(parts, " "))
	for _, clause := range splitDaemonGuardClauses(normalized) {
		if daemonGuardClauseHits(clause) {
			return true
		}
	}
	return false
}

// normalizeDaemonGuardCommand 去引号、统一小写、合并空白，并把换行当成命令分隔。
func normalizeDaemonGuardCommand(s string) string {
	s = strings.ToLower(s)
	s = strings.NewReplacer("%22", " ", "\u201c", "", "\u201d", "", "\u2018", "", "\u2019", "", "'", "", `"`, "", "\\\n", " ", "\n", ";", "\r", ";").Replace(s)
	return strings.Join(strings.Fields(s), " ")
}

// splitDaemonGuardClauses 按 shell 的命令分隔符拆成子句，逐句匹配（`a; b`、`a && b`、`a | b` 都看）。
func splitDaemonGuardClauses(s string) []string {
	replacer := strings.NewReplacer("||", ";", "&&", ";", "|", ";", ";", ";")
	out := []string{}
	for _, clause := range strings.Split(replacer.Replace(s), ";") {
		if clause = strings.TrimSpace(clause); clause != "" {
			out = append(out, clause)
		}
	}
	return out
}

// stripDaemonGuardPrefixes 跳过 sudo / doas / env 这类前置，让 `sudo systemctl restart kite-daemon` 也命中。
func stripDaemonGuardPrefixes(fields []string) []string {
	for len(fields) > 0 {
		switch fields[0] {
		case "sudo", "doas":
			fields = fields[1:]
			for len(fields) > 0 && strings.HasPrefix(fields[0], "-") {
				fields = fields[1:]
			}
		case "env":
			fields = fields[1:]
			for len(fields) > 0 && strings.Contains(fields[0], "=") {
				fields = fields[1:]
			}
		case "nohup", "exec":
			fields = fields[1:]
		default:
			return fields
		}
	}
	return fields
}

func daemonGuardClauseHits(clause string) bool {
	fields := stripDaemonGuardPrefixes(strings.Fields(clause))
	if len(fields) == 0 {
		return false
	}
	touchesDaemon := strings.Contains(clause, "kite-daemon") || strings.Contains(clause, "kite-launcher") || strings.Contains(clause, "kite daemon") || strings.Contains(clause, "kite launcher")
	verbAfter := func(start int) string {
		for _, f := range fields[start:] {
			if strings.HasPrefix(f, "-") {
				continue
			}
			return f
		}
		return ""
	}
	switch fields[0] {
	case "systemctl":
		verb := verbAfter(1)
		if !systemctlDaemonVerbs[verb] && !(verb == "disable" && strings.Contains(clause, "--now")) {
			return false
		}
		return touchesDaemon
	case "service":
		if len(fields) < 2 {
			return false
		}
		verb := verbAfter(2)
		if verb != "stop" && verb != "restart" {
			return false
		}
		return strings.Contains(fields[1], "kite-") || strings.Contains(fields[1], "kite")
	case "launchctl":
		verb := verbAfter(1)
		if !launchctlDaemonVerbs[verb] {
			return false
		}
		return strings.Contains(clause, "kite")
	case "pkill", "killall":
		return touchesDaemon
	case "kill":
		if !strings.Contains(clause, "pgrep") && !strings.Contains(clause, "pidof") {
			return false // 普通 kill 一个 pid 不在此列
		}
		return touchesDaemon
	case "stop-process":
		return touchesDaemon
	case "taskkill":
		return touchesDaemon
	}
	return false
}
