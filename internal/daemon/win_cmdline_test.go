package daemon

import (
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"testing"
)

// Windows 通过 cmd.exe /c 运行路径含空格的 .cmd 启动脚本时，拼出的命令行必须
// 用「/d /s /c + 外层引号壳 + 内层路径引用」保证 cmd.exe 剥壳后仍能正确解析带空格路径，不再截断成
// `'C:\Program'`。纯字符串逻辑、无 tag → Linux CI 亦跑（仿 proc_pty_winflags_test.go 约定）。
//
// [BatBadBut / CVE-2024-24576] 参数转义的安全性靠下面那套「cmd 两层解析 + ucrt」的纯 Go 模拟逐条钉住：
// 任意参数经 winCmdShimLine 之后，两层 cmd 解析都不得把它拆成多条命令，ucrt 还原出的 argv 必须与原参数一字不差。

func TestIsCmdShimInvocation(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want bool
	}{
		{"cmd /c shim", []string{"cmd.exe", "/c", `C:\Program Files\codex\codex.cmd`}, true},
		{"cmd /c 大小写", []string{"CMD.EXE", "/c", `x.cmd`}, true},
		{"裸 exe 直起", []string{`C:\Tools\claude.exe`, "--session-id", "k"}, false},
		{"powershell", []string{"powershell", "-NoProfile", "-File", `x.ps1`}, false},
		{"cmd 但非 /c", []string{"cmd.exe", "/k", "x.cmd"}, false},
		{"空", []string{}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isCmdShimInvocation(c.args); got != c.want {
				t.Fatalf("isCmdShimInvocation(%v) = %v, want %v", c.args, got, c.want)
			}
		})
	}
}

func TestWinCmdShimLine_SpaceInPath(t *testing.T) {
	// codex npm shim 落 Program Files（含空格）+ 一个含空格的用户参数。
	shim := `C:\Program Files\nodejs\codex.cmd`
	line, err := winCmdShimLine("cmd.exe", []string{shim, "resume", "my key"})
	if err != nil {
		t.Fatal(err)
	}
	// 必须是 /e:ON /v:OFF /d /s /c，且外层有引号壳；shim 恒加引号。
	want := `cmd.exe /e:ON /v:OFF /d /s /c "` + `"C:\Program Files\nodejs\codex.cmd" resume "my key"` + `"`
	if line != want {
		t.Fatalf("命令行拼装错\n got: %s\nwant: %s", line, want)
	}
	// 关键回归：剥掉最外一对引号（cmd /s 的行为）后，shim 路径仍被引号包住、不会按空格截断成 'C:\Program'。
	inner := stripOuterQuotes(line[len("cmd.exe /e:ON /v:OFF /d /s /c "):])
	if inner == "" || inner[0] != '"' {
		t.Fatalf("剥壳后 payload 未以引号起（路径会被空格截断）：%q", inner)
	}
	if !containsQuoted(inner, `C:\Program Files\nodejs\codex.cmd`) {
		t.Fatalf("剥壳后 shim 路径未被引号包住：%q", inner)
	}
}

// Codex 的 -c mcp_servers.kite.args=... 参数通过 cmd.exe /c 传递后，
// 数组元素的 TOML 引号必须仍在；否则 Codex 把整个 RHS 当 string，报 expected a sequence。
// 现在这类参数（含 `=` `,` `[` `'`，不在白名单）一律加引号，进程侧还原出的值必须一字不差。
func TestWinCmdShimLine_PreservesCodexMCPArray(t *testing.T) {
	shim := `C:\Program Files\nodejs\codex.cmd`
	mcpCommand := `mcp_servers.kite.command='C:\Program Files\Kite\kite-daemon.exe'`
	mcpArgs := `mcp_servers.kite.args=['mcp-stdio','--socket','C:\Users\user\AppData\Local\Temp\kite--1\kite-daemon-mcp-10812.sock']`
	assertShimRoundTrip(t, shim, []string{"-c", mcpCommand, "-c", mcpArgs})
}

// 回归 2026-10-10 Windows 真机：claude 的 `--settings {"disableAllHooks":true}` 经 claude.cmd 后
// 双引号被剔掉，claude 报 `Invalid JSON provided to --settings`。引号必须以 "" 形态过 cmd，到进程侧还原成 "。
func TestWinCmdShimLine_JSONArgSurvives(t *testing.T) {
	shim := `C:\Program Files\nodejs\claude.cmd`
	line, err := winCmdShimLine("cmd.exe", []string{shim, "--settings", `{"disableAllHooks":true}`, "--session-id", "k"})
	if err != nil {
		t.Fatal(err)
	}
	want := `cmd.exe /e:ON /v:OFF /d /s /c "` + `"C:\Program Files\nodejs\claude.cmd" --settings "{\"disableAllHooks\":true}" --session-id k` + `"`
	if line != want {
		t.Fatalf("命令行拼装错\n got: %s\nwant: %s", line, want)
	}
	assertShimRoundTrip(t, shim, []string{"--settings", `{"disableAllHooks":true}`, "--session-id", "k"})
}

func TestCmdBatArgForms(t *testing.T) {
	cases := map[string]string{
		"simple":              "simple",
		`C:\Tools\codex.cmd`:  `C:\Tools\codex.cmd`, // 白名单字符，不加引号
		"--flag=value":        `"--flag=value"`,     // = 不在白名单
		"a b":                 `"a b"`,
		"":                    `""`,
		`C:\dir\`:             `"C:\dir\\"`, // 以反斜杠结尾：加引号并翻倍
		`say "hi"`:            `"say \"hi\""`,
		`a\"b`:                `"a\\\"b"`,     // 引号前已有 1 个反斜杠：总共 2n+1 = 3 个，再接引号
		`50%`:                 `"50%%cd:~,%"`, // % 换成 %%cd:~,%
		`{"a":"x&calc.exe&"}`: `"{\"a\":\"x&calc.exe&\"}"`,
		"é":                   `"é"`, // 非 ASCII 不在白名单
	}
	for in, want := range cases {
		got, err := cmdBatArg(in)
		if err != nil || got != want {
			t.Fatalf("cmdBatArg(%q)\n got: %s (err=%v)\nwant: %s", in, got, err, want)
		}
	}
}

// 含 CR / LF / NUL 的参数无法安全经 cmd.exe 传递：直接拒绝，绝不退回普通转义。
func TestWinCmdShimLine_RejectsLineBreaksAndNul(t *testing.T) {
	shim := `C:\Program Files\nodejs\claude.cmd`
	for _, bad := range []string{"a\nb", "a\rb", "x\r\ny", "a\x00b", "\n"} {
		if line, err := winCmdShimLine("cmd.exe", []string{shim, "--p", bad}); err == nil {
			t.Fatalf("参数 %q 必须被拒绝，得到 %q", bad, line)
		}
		argv := []string{"cmd.exe", "/c", shim, "--p", bad}
		if code := checkPromptTransport("windows", true, argv); code != "prompt_transport_unsupported" {
			t.Fatalf("expected stable pre-launch rejection for %q, got %q", bad, code)
		}
	}
	for _, bad := range []string{`C:\a"b\x.cmd`, "C:\\a\nb.cmd", ""} {
		if _, err := winCmdShimLine("cmd.exe", []string{bad}); err == nil {
			t.Fatalf("shim 路径 %q 必须被拒绝", bad)
		}
	}
}

// ── 两层 cmd 解析 + ucrt 的纯 Go 模拟 ─────────────────────────────────────────────────────────
//
// 真机上 npm 垫片的末行是 `"%_prog%" "...\cli.js" %*`：cmd 先把 /c 后面的命令行解析一遍（第 1 层，含 % 展开），
// 再对垫片里展开了 %*（只做文本代入、不再展开 %）的那一行解析一遍（第 2 层），最后程序用 ucrt 的规则还原 argv。

// simEnv 是模拟 cmd 的环境：含几个「展开了就说明被注入」的哨兵变量。
var simEnv = map[string]string{
	"cd": `C:\work`, "PATH": "SENTINEL_PATH", "FOO": "SENTINEL_FOO", "CMDCMDLINE": "SENTINEL_CMDCMDLINE", "ComSpec": "SENTINEL_COMSPEC",
}

// simPercent 模拟 cmd 在命令行（非批处理）里的 % 展开：`%cd:~,%` 展开为空；已定义变量被展开；
// 空名（`%%`）与未定义变量保持字面 `%`（并从下一个字符重新找）。
func simPercent(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		if s[i] != '%' {
			b.WriteByte(s[i])
			i++
			continue
		}
		j := strings.IndexByte(s[i+1:], '%')
		if j < 0 {
			b.WriteByte('%')
			i++
			continue
		}
		j += i + 1
		name := s[i+1 : j]
		switch {
		case name == "":
			b.WriteByte('%')
			i++
		case name == "cd:~,":
			i = j + 1
		default:
			if v, ok := simEnv[name]; ok {
				b.WriteString(v)
				i = j + 1
			} else {
				b.WriteByte('%')
				i++
			}
		}
	}
	return b.String()
}

// simCmdParse 模拟 cmd 一层语句解析：引号状态每见一个 " 翻转（不认反斜杠）；引号外的 `^` 是转义（去掉它、保留下一个字符），
// 引号外其它的 & | < > ( ) 是语法（会把命令拆开 / 重定向 / 分组）→ 报错。返回去掉转义之后的文本。
func simCmdParse(text string) (string, error) {
	rs := []rune(text)
	var b strings.Builder
	inQuote := false
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		switch {
		case r == '"':
			inQuote = !inQuote
			b.WriteRune(r)
		case !inQuote && r == '^':
			if i+1 < len(rs) {
				i++
				b.WriteRune(rs[i])
			}
		case !inQuote && strings.ContainsRune("&|<>()", r):
			return "", fmt.Errorf("引号外的 %q 会被当成语法：%s", r, text)
		default:
			b.WriteRune(r)
		}
	}
	return b.String(), nil
}

// ucrtSplit 是 ucrt 的 parse_cmdline（参数部分）：反斜杠只在引号前有意义，引号内的 "" 还原成一个 "。
func ucrtSplit(line string) []string {
	var args []string
	rs := []rune(line)
	i := 0
	for {
		for i < len(rs) && (rs[i] == ' ' || rs[i] == '\t') {
			i++
		}
		if i >= len(rs) {
			return args
		}
		var cur strings.Builder
		inQuote := false
		for i < len(rs) {
			c := rs[i]
			if !inQuote && (c == ' ' || c == '\t') {
				break
			}
			if c == '\\' {
				n := 0
				for i < len(rs) && rs[i] == '\\' {
					n++
					i++
				}
				if i < len(rs) && rs[i] == '"' {
					cur.WriteString(strings.Repeat(`\`, n/2))
					if n%2 == 1 {
						cur.WriteByte('"')
						i++
					}
					continue
				}
				cur.WriteString(strings.Repeat(`\`, n))
				continue
			}
			if c == '"' {
				if inQuote && i+1 < len(rs) && rs[i+1] == '"' {
					cur.WriteByte('"')
					i += 2
					continue
				}
				inQuote = !inQuote
				i++
				continue
			}
			cur.WriteRune(c)
			i++
		}
		args = append(args, cur.String())
	}
}

// simShim 把 winCmdShimLine 的结果走一遍两层 cmd 解析 + ucrt：返回程序最终拿到的 argv，
// 或描述「被拆段」的错误。shim 路径由调用方给定（第一个记号），其余是参数文本。
func simShim(line string) ([]string, error) {
	const marker = " /c "
	k := strings.Index(line, marker)
	if k < 0 {
		return nil, fmt.Errorf("没有 /c：%s", line)
	}
	payload := line[k+len(marker):]
	if len(payload) >= 2 && payload[0] == '"' && payload[len(payload)-1] == '"' { // /s：剥最外一对
		payload = payload[1 : len(payload)-1]
	}
	// 第 1 层：% 展开 + 语句解析（去掉一层 ^ 转义）。
	layer1, err := simCmdParse(simPercent(payload))
	if err != nil {
		return nil, fmt.Errorf("第 1 层：%w", err)
	}
	// 垫片：`"%_prog%" "cli.js" %*`——%* 只做文本代入（不再展开 %），整行再被 cmd 解析一遍（再去掉一层 ^ 转义）。
	script := strings.Index(layer1[1:], `"`) // 第一个记号是带引号的 shim 路径
	rest := layer1[script+2:]
	layer2, err := simCmdParse(`"C:\node.exe" "C:\cli.js"` + rest)
	if err != nil {
		return nil, fmt.Errorf("第 2 层：%w", err)
	}
	return ucrtSplit(layer2[len(`"C:\node.exe" "C:\cli.js"`):]), nil
}

func assertShimRoundTrip(t *testing.T, shim string, args []string) {
	t.Helper()
	line, err := winCmdShimLine("cmd.exe", append([]string{shim}, args...))
	if err != nil {
		t.Fatalf("%q 被拒绝：%v", args, err)
	}
	got, err := simShim(line)
	if err != nil {
		t.Fatalf("%q 被拆段：%v\n命令行：%s", args, err, line)
	}
	if len(args) == 0 && len(got) == 0 {
		return
	}
	if !reflect.DeepEqual(got, args) {
		t.Fatalf("argv 没有原样还原\n 原：%q\n 得：%q\n命令行：%s", args, got, line)
	}
}

// 逐条对抗样例：复核报告里的注入串、%、!、结尾反斜杠 + 空格、空参数与引号混用、各种元字符。
func TestWinCmdShimRoundTrip_Adversarial(t *testing.T) {
	shim := `C:\Program Files\nodejs\claude.cmd`
	cases := []string{
		// Windows 真机对照用的两条原注入串，原样保留。
		`{"a":"x&echo PWNED>pwned.txt&"}`, `a"b&echo PWNED>pwned.txt`,
		`{"a":"x&calc.exe&"}`, `a"b&calc.exe`, `"&calc.exe&"`, `x"&calc.exe&"y`, `""`, `"`, `""""`, `a""b`,
		`%PATH%`, `%FOO%`, `%CMDCMDLINE%`, `%`, `%%`, `100%`, `%cd:~,%`, `%%cd:~,%`, `a%b%c`, `"%PATH%"`, `x"%FOO%"&calc`,
		`!PATH!`, `!`, `a!b!c`, `"!FOO!"`,
		`C:\dir\`, `C:\dir with space\`, `\`, `\\`, `a\`, `a b\`, `a\"`, `a\\"`, `a\\\"b`, `"\"`, `\"\`,
		``, ` `, "\t", `a b`, `a  b`, ` leading`, `trailing `,
		`a&b`, `a|b`, `a<b`, `a>b`, `a^b`, `(a)`, `a&&b`, `a||b`, `a>>b`, `2>&1`, `^&`, `^"`, `a^"b&c`,
		`--flag=value`, `a,b;c=d`, `'single'`, "`tick`", `$(whoami)`, `$env:PATH`, `@echo off`,
		`é`, `中文 参数`, `emoji😀&calc`, `a"é"b`,
		`mcp_servers.kite.args=['mcp-stdio','--socket','C:\Users\x\y.sock']`,
		`{"mcpServers":{}}`, `{"a":"b\"c"}`, `{"path":"C:\\dir\\"}`,
	}
	for _, c := range cases {
		assertShimRoundTrip(t, shim, []string{c})
		assertShimRoundTrip(t, shim, []string{"--first", c, "--last"})
	}
	assertShimRoundTrip(t, shim, cases[:20]) // 多个参数一起
	assertShimRoundTrip(t, shim, nil)
}

// 随机对抗：字母表偏向元字符与引号 / 反斜杠 / % / !，固定种子可复现。
func TestWinCmdShimRoundTrip_Random(t *testing.T) {
	shim := `C:\Program Files\nodejs\claude.cmd`
	alphabet := []rune{'a', 'b', '1', ' ', '\t', '"', '"', '"', '\\', '\\', '&', '|', '<', '>', '^', '%', '%', '!', '(', ')', ',', ';', '=', '\'', '-', '.', 'é', '$'}
	rng := rand.New(rand.NewSource(20241010))
	for i := 0; i < 30000; i++ {
		n := 1 + rng.Intn(3)
		args := make([]string, n)
		for j := range args {
			length := rng.Intn(10)
			var b strings.Builder
			for k := 0; k < length; k++ {
				b.WriteRune(alphabet[rng.Intn(len(alphabet))])
			}
			args[j] = b.String()
		}
		assertShimRoundTrip(t, shim, args)
	}
}

// 对照：旧写法（\" 转义、引号外补 ^）在模拟里确实会被拆段——证明这套模拟抓得住 BatBadBut，
// 不是只会点头。复核报告里的两条注入串都要抓到。
func TestSimulationCatchesTheOldEscapings(t *testing.T) {
	oldQuote := func(s string) string {
		if !strings.ContainsAny(s, " \t\"&|<>()^") {
			return s
		}
		var b strings.Builder
		b.WriteByte('"')
		bs := 0
		for _, r := range s {
			switch r {
			case '\\':
				bs++
			case '"':
				b.WriteString(strings.Repeat(`\`, bs*2+1))
				b.WriteByte('"')
				bs = 0
			default:
				b.WriteString(strings.Repeat(`\`, bs))
				bs = 0
				b.WriteRune(r)
			}
		}
		b.WriteString(strings.Repeat(`\`, bs*2))
		b.WriteByte('"')
		return b.String()
	}
	// 第 1 轮的写法：只补一层 ^。第 1 层吃掉它、第 2 层（%* 再解析）暴露——模拟必须抓到。
	oneLevel := func(payload string) string {
		return strings.ReplaceAll(cmdCaretOutside(payload), "^^^", "^")
	}
	for _, evil := range []string{`{"a":"x&calc.exe&"}`, `a"b&calc.exe`} {
		payload := `"C:\Program Files\nodejs\claude.cmd" ` + oldQuote(evil)
		for name, line := range map[string]string{
			"无保护":  "cmd.exe /d /s /c \"" + payload + "\"",
			"只补一层": "cmd.exe /d /s /c \"" + oneLevel(payload) + "\"",
		} {
			if _, err := simShim(line); err == nil {
				t.Fatalf("模拟没能抓到旧写法（%s）对 %q 的注入：%s", name, evil, line)
			}
		}
	}
}

// stripOuterQuotes 模拟 cmd /s 剥「最外一对」引号：若首尾都是引号则各去一个。
func stripOuterQuotes(s string) string {
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		return s[1 : len(s)-1]
	}
	return s
}

func containsQuoted(payload, path string) bool {
	return len(payload) > 0 && indexOf(payload, `"`+path+`"`) >= 0
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
