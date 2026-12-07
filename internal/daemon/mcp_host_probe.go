package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// check_host：在**宿主命名空间**里回答「这台机器上某个端口 / 进程 / 容器还在不在」。
//
// 🔴 2026-09-06：codex 一次性调用默认给命令套 bwrap 沙箱（PID namespace），
// 执行体与领队在沙箱里 `ps` / `lsof`，宿主上活着的 vite dev server 在它们眼里「不存在」——
// 两级核实把「看不见」写成了「不存在」，一个客观事实在三方之间给出了两个答案。
// 云鸢的 MCP 服务跑在 daemon 进程里、不在沙箱里，所以这一件只读的核验由它来做才可信。
// 它不杀进程、不关端口、不动容器：核验是核验，回收是另一件要人授权的事。

const toolCheckHost = "kite_check_host"

func checkHostTool() mcpTool {
	return mcpTool{
		Name:        toolCheckHost,
		Annotations: sessiontools.ReadOnly(),
		Description: "问这台机器（宿主，不是你所在的沙箱）：这些端口有没有在监听、这些进程还在不在、" +
			"有哪些容器在跑。只读、不改任何东西。你在沙箱里跑 ps / lsof / ss 看不到宿主上的进程与端口，" +
			"凡是「残留进程 / 端口 / 容器」这类断言都用它核实，别把「沙箱里看不见」写成「不存在」。",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"ports": map[string]any{
					"type": "array", "items": map[string]any{"type": "integer"},
					"description": "要核实的 TCP 端口号（宿主上是否有进程在监听）。",
				},
				"pids": map[string]any{
					"type": "array", "items": map[string]any{"type": "integer"},
					"description": "要核实的进程号（宿主上是否还存在）。",
				},
				"process_patterns": map[string]any{
					"type": "array", "items": map[string]any{"type": "string"},
					"description": "按命令行匹配进程（等价 pgrep -f），比如 \"vite\" 或 \"node .*dev\"。",
				},
				"containers": map[string]any{
					"type":        "boolean",
					"description": "true = 列出宿主上正在运行的容器（docker ps）。",
				},
			},
			"additionalProperties": false,
		},
	}
}

type checkHostArgs struct {
	Ports           []int    `json:"ports"`
	PIDs            []int    `json:"pids"`
	ProcessPatterns []string `json:"process_patterns"`
	Containers      bool     `json:"containers"`
}

func (s *mcpServer) callCheckHost(ctx context.Context, raw json.RawMessage) toolResult {
	var args checkHostArgs
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &args); err != nil {
			return textResult("check_host 参数无效："+err.Error(), true)
		}
	}
	if len(args.Ports) == 0 && len(args.PIDs) == 0 && len(args.ProcessPatterns) == 0 && !args.Containers {
		return textResult("check_host 至少给一项：ports / pids / process_patterns / containers", true)
	}
	if len(args.Ports) > 64 || len(args.PIDs) > 64 || len(args.ProcessPatterns) > 16 {
		return textResult("check_host 一次最多核实 64 个端口、64 个进程号、16 个模式", true)
	}
	probeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return textResult(renderHostProbe(probeCtx, args, hostProbeNow()), false)
}

// hostProbeReport 是一次核验的结果：每一项都是「问了什么、宿主怎么说」，答不了的如实写「无法核实」。
type hostProbeReport struct {
	OS         string
	Ports      map[int]hostPortProbe
	PIDs       map[int]bool
	Patterns   map[string][]int
	Containers []string
	Notes      []string
}

type hostPortProbe struct {
	Listening bool
	PID       int
	Command   string
}

func hostProbeNow() func() time.Time { return time.Now }

func renderHostProbe(ctx context.Context, args checkHostArgs, now func() time.Time) string {
	report := hostProbeReport{OS: runtime.GOOS, Ports: map[int]hostPortProbe{}, PIDs: map[int]bool{}, Patterns: map[string][]int{}}
	if len(args.Ports) > 0 {
		listening, note := listeningTCPPorts(ctx)
		if note != "" {
			report.Notes = append(report.Notes, note)
		}
		for _, port := range args.Ports {
			probe := hostPortProbe{}
			if owner, ok := listening[port]; ok {
				probe.Listening = true
				probe.PID = owner.PID
				probe.Command = owner.Command
			}
			report.Ports[port] = probe
		}
	}
	for _, pid := range args.PIDs {
		report.PIDs[pid] = hostProcessAlive(pid)
	}
	for _, pattern := range args.ProcessPatterns {
		pattern = strings.TrimSpace(pattern)
		if pattern == "" {
			continue
		}
		pids, note := processesMatching(ctx, pattern)
		if note != "" {
			report.Notes = append(report.Notes, note)
		}
		report.Patterns[pattern] = pids
	}
	if args.Containers {
		containers, note := runningContainers(ctx)
		if note != "" {
			report.Notes = append(report.Notes, note)
		}
		report.Containers = containers
	}
	return report.render(now())
}

func (r hostProbeReport) render(at time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "宿主核验（%s，%s）：\n", r.OS, at.UTC().Format(time.RFC3339))
	ports := make([]int, 0, len(r.Ports))
	for port := range r.Ports {
		ports = append(ports, port)
	}
	sort.Ints(ports)
	for _, port := range ports {
		probe := r.Ports[port]
		if probe.Listening {
			owner := ""
			if probe.PID > 0 {
				owner = fmt.Sprintf("，pid %d", probe.PID)
				if probe.Command != "" {
					owner += " " + probe.Command
				}
			}
			fmt.Fprintf(&b, "- 端口 %d：**在监听**%s\n", port, owner)
		} else {
			fmt.Fprintf(&b, "- 端口 %d：没有进程在监听\n", port)
		}
	}
	pids := make([]int, 0, len(r.PIDs))
	for pid := range r.PIDs {
		pids = append(pids, pid)
	}
	sort.Ints(pids)
	for _, pid := range pids {
		if r.PIDs[pid] {
			fmt.Fprintf(&b, "- 进程 %d：**还在**\n", pid)
		} else {
			fmt.Fprintf(&b, "- 进程 %d：不存在\n", pid)
		}
	}
	patterns := make([]string, 0, len(r.Patterns))
	for pattern := range r.Patterns {
		patterns = append(patterns, pattern)
	}
	sort.Strings(patterns)
	for _, pattern := range patterns {
		if hits := r.Patterns[pattern]; len(hits) > 0 {
			parts := make([]string, 0, len(hits))
			for _, pid := range hits {
				parts = append(parts, strconv.Itoa(pid))
			}
			fmt.Fprintf(&b, "- 命令行匹配 %q：**有** %d 个进程（pid %s）\n", pattern, len(hits), strings.Join(parts, ", "))
		} else {
			fmt.Fprintf(&b, "- 命令行匹配 %q：没有匹配的进程\n", pattern)
		}
	}
	if r.Containers != nil {
		if len(r.Containers) == 0 {
			b.WriteString("- 容器：没有正在运行的容器\n")
		} else {
			fmt.Fprintf(&b, "- 容器：%d 个在跑\n", len(r.Containers))
			for _, line := range r.Containers {
				b.WriteString("  - " + line + "\n")
			}
		}
	}
	for _, note := range r.Notes {
		b.WriteString("- ⚠ " + note + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

type hostPortOwner struct {
	PID     int
	Command string
}

// listeningTCPPorts 列出宿主上处于 LISTEN 的 TCP 端口。Linux 读 /proc/net/tcp{,6}（不依赖外部命令），
// Windows 读 netstat -ano，其它系统退回 lsof；都不通时如实说「无法核实」。
func listeningTCPPorts(ctx context.Context) (map[int]hostPortOwner, string) {
	out := map[int]hostPortOwner{}
	if runtime.GOOS == "linux" {
		found := false
		for _, path := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
			ports, err := parseProcNetTCP(path)
			if err != nil {
				continue
			}
			found = true
			for _, port := range ports {
				if _, exists := out[port]; !exists {
					out[port] = hostPortOwner{}
				}
			}
		}
		if found {
			// 端口归属（pid / 命令）尽力从 ss 补：补不到不影响「在不在监听」这个结论。
			for port, owner := range listeningOwnersViaSS(ctx) {
				if _, exists := out[port]; exists {
					out[port] = owner
				}
			}
			return out, ""
		}
	}
	probe := listeningOwnersViaLsof
	if runtime.GOOS == "windows" {
		probe = listeningOwnersViaNetstat
	}
	owners, err := probe(ctx)
	if err != nil {
		return out, "端口监听状态无法核实：" + err.Error()
	}
	return owners, ""
}

// listeningOwnersViaNetstat 是 Windows 上的探测：`netstat -ano -p TCP` 取监听端口与进程号，
// 再用 `tasklist` 把进程号翻成程序名（翻不到只留进程号，不影响「在不在监听」）。
func listeningOwnersViaNetstat(ctx context.Context) (map[int]hostPortOwner, error) {
	raw, err := newSysCmd(ctx, "netstat", "-ano", "-p", "TCP").Output()
	if err != nil {
		return nil, fmt.Errorf("netstat 不可用（%v）", err)
	}
	out := parseNetstatListening(string(raw))
	if len(out) == 0 {
		return out, nil
	}
	if names, err := newSysCmd(ctx, "tasklist", "/FO", "CSV", "/NH").Output(); err == nil {
		byPID := parseTasklistCSV(string(names))
		for port, owner := range out {
			owner.Command = byPID[owner.PID]
			out[port] = owner
		}
	}
	return out, nil
}

// parseNetstatListening 解析 `netstat -ano -p TCP` 的输出。判「在监听」不看状态字（它随系统语言本地化），
// 看对端地址的端口是 0：TCP 行只有监听口的对端是 0.0.0.0:0 / [::]:0。
func parseNetstatListening(raw string) map[int]hostPortOwner {
	out := map[int]hostPortOwner{}
	for _, line := range strings.Split(raw, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 || !strings.EqualFold(fields[0], "TCP") {
			continue
		}
		if portOfAddr(fields[2]) != 0 {
			continue
		}
		port := portOfAddr(fields[1])
		if port <= 0 {
			continue
		}
		pid, err := strconv.Atoi(fields[len(fields)-1])
		if err != nil {
			continue
		}
		if _, dup := out[port]; !dup {
			out[port] = hostPortOwner{PID: pid}
		}
	}
	return out
}

// portOfAddr 取 "0.0.0.0:5173" / "[::]:5173" / "[::1]:0" 末尾的端口；解析不出返回 -1。
func portOfAddr(addr string) int {
	colon := strings.LastIndex(addr, ":")
	if colon < 0 {
		return -1
	}
	port, err := strconv.Atoi(addr[colon+1:])
	if err != nil {
		return -1
	}
	return port
}

// parseTasklistCSV 解析 `tasklist /FO CSV /NH`：每行 "映像名","PID",…；返回 PID → 映像名。
func parseTasklistCSV(raw string) map[int]string {
	out := map[int]string{}
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "\"") {
			continue
		}
		cols := strings.Split(strings.Trim(line, "\""), "\",\"")
		if len(cols) < 2 {
			continue
		}
		if pid, err := strconv.Atoi(cols[1]); err == nil {
			out[pid] = cols[0]
		}
	}
	return out
}

func parseProcNetTCP(path string) ([]int, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	ports := make([]int, 0, 16)
	first := true
	for scanner.Scan() {
		if first {
			first = false
			continue
		}
		fields := strings.Fields(scanner.Text())
		if len(fields) < 4 || fields[3] != "0A" {
			continue
		}
		local := fields[1]
		colon := strings.LastIndex(local, ":")
		if colon < 0 {
			continue
		}
		port, err := strconv.ParseInt(local[colon+1:], 16, 32)
		if err != nil {
			continue
		}
		ports = append(ports, int(port))
	}
	return ports, scanner.Err()
}

func listeningOwnersViaSS(ctx context.Context) map[int]hostPortOwner {
	out := map[int]hostPortOwner{}
	raw, err := newSysCmd(ctx, "ss", "-ltnpH").Output()
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		colon := strings.LastIndex(fields[3], ":")
		if colon < 0 {
			continue
		}
		port, err := strconv.Atoi(fields[3][colon+1:])
		if err != nil {
			continue
		}
		owner := hostPortOwner{}
		if users := strings.Index(line, "users:(("); users >= 0 {
			rest := line[users+len("users:(("):]
			if quote := strings.Index(rest, "\""); quote == 0 {
				if end := strings.Index(rest[1:], "\""); end >= 0 {
					owner.Command = rest[1 : 1+end]
				}
			}
			if pidAt := strings.Index(rest, "pid="); pidAt >= 0 {
				pidStr := rest[pidAt+4:]
				if comma := strings.IndexAny(pidStr, ",)"); comma >= 0 {
					pidStr = pidStr[:comma]
				}
				owner.PID, _ = strconv.Atoi(pidStr)
			}
		}
		out[port] = owner
	}
	return out
}

func listeningOwnersViaLsof(ctx context.Context) (map[int]hostPortOwner, error) {
	raw, err := newSysCmd(ctx, "lsof", "-nP", "-iTCP", "-sTCP:LISTEN").Output()
	if err != nil {
		return nil, fmt.Errorf("lsof 不可用（%v）", err)
	}
	out := map[int]hostPortOwner{}
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 9 || fields[0] == "COMMAND" {
			continue
		}
		name := fields[8]
		colon := strings.LastIndex(name, ":")
		if colon < 0 {
			continue
		}
		port, err := strconv.Atoi(strings.TrimSuffix(name[colon+1:], "(LISTEN)"))
		if err != nil {
			continue
		}
		pid, _ := strconv.Atoi(fields[1])
		out[port] = hostPortOwner{PID: pid, Command: fields[0]}
	}
	return out, nil
}

func hostProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	if runtime.GOOS == "linux" {
		_, err := os.Stat("/proc/" + strconv.Itoa(pid))
		return err == nil
	}
	process, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return process.Signal(syscall.Signal(0)) == nil
}

func processesMatching(ctx context.Context, pattern string) ([]int, string) {
	raw, err := newSysCmd(ctx, "pgrep", "-f", "--", pattern).Output()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok && exitErr.ExitCode() == 1 {
			return []int{}, "" // pgrep：没有匹配
		}
		return nil, fmt.Sprintf("按命令行匹配进程无法核实（pgrep：%v）", err)
	}
	pids := make([]int, 0, 4)
	self := os.Getpid()
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		pid, err := strconv.Atoi(strings.TrimSpace(line))
		if err != nil || pid == self {
			continue
		}
		pids = append(pids, pid)
	}
	sort.Ints(pids)
	return pids, ""
}

func runningContainers(ctx context.Context) ([]string, string) {
	raw, err := newSysCmd(ctx, "docker", "ps", "--format", "{{.Names}}\t{{.Image}}\t{{.Status}}").Output()
	if err != nil {
		return []string{}, fmt.Sprintf("容器列表无法核实（docker ps：%v）", err)
	}
	lines := make([]string, 0, 8)
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		lines = append(lines, strings.ReplaceAll(line, "\t", " · "))
	}
	return lines, ""
}
