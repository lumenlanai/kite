package daemon

import (
	"errors"
	"strings"
)

// Windows 命令行拼装（纯字符串逻辑，无 tag → Linux CI 也能跑回归，仿 proc_pty_winflags.go 约定）。
//
// 根治：Windows 上 codex/claude 的 npm shim 常落 `C:\Program Files\...\<vendor>.cmd`
// （含空格）。旧 ConPTY 路把它拼成 `cmd.exe /c "C:\Program Files\...\codex.cmd" args` 交给 CreateProcess，
// 而 cmd.exe 的引号规则会把整条命令行**最外层的首尾引号一并剥掉**——`"C:\Program Files\...\codex.cmd" args`
// 首字符是引号、末位（arg 尾）也可能是引号，剥掉后 `C:\Program Files\...\codex.cmd` 的空格暴露 →
// cmd 按空格截断成 `'C:\Program'` → 报「不是内部或外部命令」。
//
// 修法：`cmd.exe /e:ON /v:OFF /d /s /c "<payload>"`——
//   - /s 让 cmd 只剥「最外一对」引号（正是我们额外加的壳），payload 内层对含空格路径/参数的引用得以保留，
//     剥壳后 cmd 再正确解析出带空格的 shim 路径；
//   - /d 跳过 AutoRun 注册表脚本，避免用户机装了 AutoRun 干扰 shim 启动；
//   - /e:ON 保证命令扩展开启（`%cd:~,%` 这种变量切片依赖它），/v:OFF 关掉延迟展开（`!VAR!`）。
//
// 🔴 参数转义要同时过三道关（BatBadBut / CVE-2024-24576 同类问题）：
// npm 的 .cmd 垫片末行是 `"%_prog%" "...\cli.js" %*`，cmd 会把 /c 后面的命令行解析一遍（第 1 层），
// 再把垫片里展开了 %* 的那一行解析一遍（第 2 层），最后真正的程序（node 的 ucrt、claude 的 Bun 运行时…）
// 再把命令行还原成 argv。cmd 的引号状态每见一个 `"` 就翻转、不认反斜杠，所以：
//   - 程序侧用标准的 `\"`（2n+1 个反斜杠 + 引号）写字面引号，**不用 Rust 的 `""`**：
//     `""` 只有 ucrt 认——2026-10-10 Windows 真机，claude 2.1.202（Bun）把 `{"mcpServers":{}}` 读成了
//     `{"mcpServers:{}} --p…`，探针又回到 probe_not_ready；node 则正常。`\"` 两边都认；
//   - cmd 眼里「引号外」的 `& | < > ^ ( )` 一律补**两层** `^`（cmdCaretOutside）：第 1 层吃掉一层、第 2 层
// （%* 代入后再解析一次）吃掉第二层，程序拿到的仍是原字符。只补一层（此改动第 1 轮的写法）会在第 2 层暴露——
//     `{"a":"x&calc.exe&"}` 能被拆出独立命令；
//   - `"` 之前的反斜杠翻倍，结尾的反斜杠在收尾引号前同样翻倍，以 `\` 结尾的参数一律加引号；
//   - `%` 写成 `%%cd:~,%`（`%cd:~,%` 展开为空），含 `%` 的参数一律加引号；
//   - 参数含 CR / LF / NUL 直接拒绝（cmd 会把换行当成命令分隔）；
//   - 只有 ASCII 字母数字与 `#$*+-./:?@\_` 可以不加引号，其余一律加引号（白名单，不是黑名单）。
// ⚠️ 适用范围：上面的「三个 ^」（第 1 层 + 第 2 层 + 字符本身）只对**恰好两层解析的标准垫片**成立——
// npm / pnpm / yarn / scoop 生成的垫片，末行都是一次 `%*` 代入。手写的、或再套一层 `cmd /c` / `call` 的垫片
// 会多出一层解析，`^` 的层数就不够，不在保证范围内。
// 两层 cmd 解析与 ucrt 的往返由 win_cmdline_test.go 里的纯 Go 模拟逐条钉住；真机（node 与 claude）另验。

// isCmdShimInvocation 判断一条已解析的 argv 是否是「cmd.exe /c …」的 shim 启动
// （agentExecCmd 对 .cmd/.bat 后缀产出的形态）。args[0] 恒为调用名 "cmd.exe"（见 newSysCmd）。
func isCmdShimInvocation(args []string) bool {
	if len(args) < 2 || args[1] != "/c" {
		return false
	}
	return strings.EqualFold(winBase(args[0]), "cmd.exe")
}

// winBase 取路径最后一段，同时兼容 `\` 与 `/` 分隔（不依赖运行平台的 filepath 分隔符，保 Linux 下断言正确）。
func winBase(p string) string {
	if i := strings.LastIndexAny(p, `\/`); i >= 0 {
		return p[i+1:]
	}
	return p
}

// cmdBatPrefix 是 cmd.exe 一侧的固定开关：/e:ON 命令扩展、/v:OFF 关延迟展开、/d 不读 AutoRun、/s 只剥最外一对引号。
const cmdBatSwitches = " /e:ON /v:OFF /d /s /c "

// winCmdShimLine 为「cmd.exe /c 跑 .cmd/.bat shim」构造 CreateProcess 命令行字符串。
// cmdExe = cmd.exe 调用名（args[0]）；rest = `/c` 之后的实参（resolved shim 绝对路径 + 用户参数）。
// 产出：`cmd.exe /e:ON /v:OFF /d /s /c "<shim> <arg>…"`，参数按 cmdBatArg 转义。
// 参数含 CR / LF / NUL、shim 路径含 `"` 时返回错误（调用方必须拒绝启动，不得退回普通转义）。
func winCmdShimLine(cmdExe string, rest []string) (string, error) {
	if len(rest) == 0 {
		return "", errors.New("win_cmdline: 缺少 shim 路径")
	}
	exe, err := winExeToken(cmdExe)
	if err != nil {
		return "", err
	}
	payload := make([]string, 0, len(rest))
	for i, a := range rest {
		var quoted string
		if i == 0 {
			quoted, err = cmdBatScript(a)
		} else {
			quoted, err = cmdBatArg(a)
		}
		if err != nil {
			return "", err
		}
		payload = append(payload, quoted)
	}
	return exe + cmdBatSwitches + `"` + cmdCaretOutside(strings.Join(payload, " ")) + `"`, nil
}

// winExeToken 给命令行里的第一个记号（cmd.exe 的路径）加 CreateProcess 要求的引号。路径里不会有 `"`。
func winExeToken(path string) (string, error) {
	if path == "" || strings.ContainsAny(path, "\"\r\n\x00") {
		return "", errors.New("win_cmdline: 可执行路径不合法")
	}
	if strings.ContainsAny(path, " \t") {
		return `"` + path + `"`, nil
	}
	return path, nil
}

// cmdBatScript 给 shim 路径加引号（恒加）：路径里的 `%` 同样要换成 `%%cd:~,%`，含 `"` / 换行 / NUL 的一律拒绝。
func cmdBatScript(path string) (string, error) {
	if path == "" || strings.ContainsAny(path, "\"\r\n\x00") {
		return "", errors.New("win_cmdline: shim 路径不合法")
	}
	return `"` + strings.ReplaceAll(path, "%", "%%cd:~,%") + `"`, nil
}

// cmdBatSafe 是不加引号也安全的字符白名单：ASCII 字母数字与 `#$*+-./:?@\_`。
func cmdBatSafe(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		return true
	}
	return strings.ContainsRune(`#$*+-./:?@\_`, r)
}

// cmdBatArg 把一个参数转成可放进 `cmd /c "… %*"` 的形态（Rust BatBadBut 修法，见文件头）。
func cmdBatArg(arg string) (string, error) {
	if strings.ContainsAny(arg, "\r\n\x00") {
		return "", errors.New("win_cmdline: 参数含换行或 NUL，无法安全经 cmd.exe 传递")
	}
	quote := arg == "" || strings.HasSuffix(arg, `\`)
	if !quote {
		for _, r := range arg {
			if !cmdBatSafe(r) {
				quote = true
				break
			}
		}
	}
	if !quote {
		return arg, nil
	}
	var b strings.Builder
	b.WriteByte('"')
	backslashes := 0
	for _, r := range arg {
		switch r {
		case '\\':
			backslashes++
			b.WriteRune(r)
			continue
		case '"':
			// 字面引号写成 \"：引号之前已写出 n 个反斜杠，再补 n+1 个（总共 2n+1）。
			b.WriteString(strings.Repeat(`\`, backslashes+1))
		case '%':
			b.WriteString("%%cd:~,")
		}
		backslashes = 0
		b.WriteRune(r)
	}
	// 结尾的反斜杠在收尾引号前翻倍，免得把收尾引号吃掉。
	b.WriteString(strings.Repeat(`\`, backslashes))
	b.WriteByte('"')
	return b.String(), nil
}

// cmdCaretOutside 给整条 payload 里「cmd 眼里不在引号内」的元字符补两层 `^`。
//
// cmd 的引号状态每见一个 `"` 就翻转（`\"` 也翻转），转义引号之间的内容落在「引号外」，里面的 `& | < > ^ ( )`
// 会被当成语法。垫片里 %* 代入后整行会被再解析一遍，所以一层 `^` 不够：第 1 层吃掉一层、第 2 层吃掉第二层，
// 程序最终拿到的仍是原字符（`^` 自己写成 `^^^^`）。引号内的字符 cmd 不解释，保持原样（那里的 `^` 是字面量）。
func cmdCaretOutside(payload string) string {
	var b strings.Builder
	inQuote := false
	for _, r := range payload {
		switch {
		case r == '"':
			inQuote = !inQuote
		case !inQuote && strings.ContainsRune("&|<>^()", r):
			b.WriteString("^^^")
		}
		b.WriteRune(r)
	}
	return b.String()
}
