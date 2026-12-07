package daemon

import (
	"sort"
	"strings"
)

// ── 收割时留下执行方声明保留的调试服务──
//
// 一次性执行跑满预算或被取消时，daemon 按进程组整组收割（防孤儿，proc_remote_exec_unix.go）。
// 可执行方在这一轮里起的调试服务也在这个组里——而它请用户看的正是那一页：执行方一被收割，
// 那一页跟着没了，用户点开只剩「连不上」。
//
// 执行方在 ask_to_show 里显式声明 keep_running，这台 daemon 就记下「这一次执行的这个端口要留着」；
// 收割时，正在监听这些端口的进程（连同它在组内的父链与子孙）一个信号都不发，其余照杀。
//
// 🔴 边界：
//   - 只管**云鸢自己发出的**收割信号。CLI 自己退出时怎么处理它起的子进程不归云鸢管——要让服务
//     活过这一轮，执行方得以后台方式启动它、把输出重定向到文件；
//   - 只对**一次性执行**生效：有人在看的会话是人开人关的，关掉时它起的进程照常一起收掉；
//   - 留下来之后云鸢不再管它：调试链接到期只关链接、不杀服务，也不会替它重启；
//   - 枚举不出组员时退到「只收组长」：宁可多留几个进程，也不违背「声明保留的不杀」。

// keepServingOutcome 是一次「保留声明」的下落，工具据此说清到底记没记下。
type keepServingOutcome int

const (
	// keepServingKept —— 记下了：这次执行收尾被收割时，监听这个端口的进程不杀。
	keepServingKept keepServingOutcome = iota
	// keepServingNotOneShot —— 这不是一次性执行（有人在看的会话、本机直接跑的 CLI），不适用。
	keepServingNotOneShot
	// keepServingUnsupported —— 这台机器上做不到（枚举不了进程组与监听端口）。
	keepServingUnsupported
)

// KeepServingPort 记下「这一次执行里，这个端口上的服务收尾时要留着」。
//
// sessionID 是 MCP 连接绑定的上下文标识：一次性执行填的是那次调用的 reqId，与取消登记表同一把键，
// 所以「在不在跑的一次性执行里」就是「取消登记表里有没有它」。
func (l *RelayLink) KeepServingPort(sessionID string, port int) keepServingOutcome {
	if !procGroupSparingSupported {
		return keepServingUnsupported
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || port <= 0 || port > 65535 {
		return keepServingNotOneShot
	}
	l.remoteAgentMu.Lock()
	defer l.remoteAgentMu.Unlock()
	if _, running := l.remoteAgentCancel[sessionID]; !running {
		return keepServingNotOneShot
	}
	if l.remoteAgentKeepPorts == nil {
		l.remoteAgentKeepPorts = make(map[string]map[int]bool)
	}
	ports := l.remoteAgentKeepPorts[sessionID]
	if ports == nil {
		ports = make(map[int]bool)
		l.remoteAgentKeepPorts[sessionID] = ports
	}
	ports[port] = true
	return keepServingKept
}

// keptServingPorts 取这次执行声明保留的端口（升序，便于日志与断言）。
func (l *RelayLink) keptServingPorts(reqID string) []int {
	l.remoteAgentMu.Lock()
	defer l.remoteAgentMu.Unlock()
	set := l.remoteAgentKeepPorts[reqID]
	out := make([]int, 0, len(set))
	for port := range set {
		out = append(out, port)
	}
	sort.Ints(out)
	return out
}

// forgetKeptServingPorts 在这次执行结束后清掉登记：reqId 不会复用，留着只会越积越多。
func (l *RelayLink) forgetKeptServingPorts(reqID string) {
	l.remoteAgentMu.Lock()
	delete(l.remoteAgentKeepPorts, reqID)
	l.remoteAgentMu.Unlock()
}

// procGroupMember 是进程组里的一个进程。
type procGroupMember struct {
	PID  int
	PPID int
}

// sparedProcGroupMembers 算出收割时要留下的进程：正在监听声明端口的进程、它们在组内的祖先
// （组长除外）与子孙。纯函数，便于逐维断言。
//
//   - 组长永远不留：它就是这一次执行本身，要留的是它起的服务；
//   - 祖先要留：pnpm / npm 这类启动器收到信号会把信号转给它起的子进程——杀了父，服务照样没了；
//   - 子孙要留：监听端口的常常是主进程，干活的是它的 worker。
func sparedProcGroupMembers(members []procGroupMember, listeners []int, leader int) map[int]bool {
	byPID := make(map[int]procGroupMember, len(members))
	children := make(map[int][]int, len(members))
	for _, member := range members {
		byPID[member.PID] = member
		children[member.PPID] = append(children[member.PPID], member.PID)
	}
	spared := make(map[int]bool)
	var keepDescendants func(pid int)
	keepDescendants = func(pid int) {
		// 从组内某个非组长进程往下走，走不到组长（组长是整组的根）；组长本身在下面的循环里就被挡掉。
		if spared[pid] {
			return
		}
		spared[pid] = true
		for _, child := range children[pid] {
			if _, inGroup := byPID[child]; inGroup {
				keepDescendants(child)
			}
		}
	}
	for _, pid := range listeners {
		member, inGroup := byPID[pid]
		if !inGroup || pid == leader {
			continue
		}
		keepDescendants(pid)
		parent := member.PPID
		for hops := 0; hops < len(members) && parent != leader; hops++ {
			ancestor, inGroup := byPID[parent]
			if !inGroup {
				break
			}
			spared[parent] = true
			parent = ancestor.PPID
		}
	}
	return spared
}
