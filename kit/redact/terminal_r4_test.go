package redact

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

const (
	longS  = "\u017f" // ſ：(?i) 把它当成 s
	kelvin = "\u212a" // K：(?i) 把它当成 k
)

// mustBlockWhatBytesBlocks：前提是 Bytes 对去掉转义序列后的可见文本本来就能挡（否则用例本身无效），
// 再要求 Terminal 也挡住且幂等。
func mustBlockWhatBytesBlocks(t *testing.T, name, screen string) {
	t.Helper()
	if visible := Bytes([]byte(ansi.Strip(screen))); bytes.Contains(visible, []byte("CANARY")) {
		t.Errorf("%s: 前提不成立：Bytes 本来就挡不住: %q", name, visible)
		return
	}
	got := Terminal([]byte(screen))
	if bytes.Contains(got, []byte("CANARY")) {
		t.Errorf("%s: 漏出: %q", name, got)
	}
	if again := Terminal(got); !bytes.Equal(again, got) {
		t.Errorf("%s: 不幂等: %q -> %q", name, got, again)
	}
}

func repeatTo(unit string, size int) []byte {
	return []byte(strings.Repeat(unit, size/len(unit)))
}

// 复审 r3 P1-2：线索密集 / 长标识符 / 长空白的输入不能退化成平方级。
// 判据是工作量而不是墙钟：workCounter 数正则扫过的字节、预筛与 reach 走过的字节、填充的字节。
// 输入每放大一倍，线性实现的工作量约放大 2 倍，平方级约 4 倍；上限取 3 倍，这个比例与机器负载无关
// （墙钟耗时在满载机器上会被调度噪声放大几十倍，旧版曾因此在 CI 上偶发变红）。
func TestTerminalScalesLinearlyOnPathologicalInputs(t *testing.T) {
	shapes := map[string]func(size int) []byte{
		"token-run":         func(n int) []byte { return repeatTo("token", n) },
		"password-run":      func(n int) []byte { return repeatTo("password", n) },
		"secret-run":        func(n int) []byte { return repeatTo("secret_access_key", n) },
		"assign-one-line":   func(n int) []byte { return repeatTo("password=x ", n) },
		"bearer-one-line":   func(n int) []byte { return repeatTo("Bearer x ", n) },
		"aws-one-line":      func(n int) []byte { return repeatTo("secret_access_key=x ", n) },
		"assign-then-eol":   func(n int) []byte { return repeatTo("token: ", n) },
		"newline-separated": func(n int) []byte { return repeatTo("token:\n", n) },
		"long-spaces":       func(n int) []byte { return []byte("token" + strings.Repeat(" ", n) + "=x") },
		"hint-then-spaces":  func(n int) []byte { return repeatTo("token  ", n) },
		// 一长串线索挨在一起，后面再跟很长的空白 / 分隔后的空白：每个线索的「段尾之后」判定结果相同，只能算一次。
		"run-then-spaces": func(n int) []byte { return []byte(strings.Repeat("token", n/10) + strings.Repeat(" ", n/2) + "=x") },
		"run-then-eq-spaces": func(n int) []byte {
			return []byte(strings.Repeat("token", n/10) + "=" + strings.Repeat(" ", n/2) + "x")
		},
		"run-then-quotes": func(n int) []byte { return []byte(strings.Repeat("password", n/16) + strings.Repeat("\"", n/2) + ":x") },
		"kelvin-run":      func(n int) []byte { return repeatTo("to"+kelvin+"en", n) },
		// 下面几种形态覆盖前置转义扫描、折叠副本、渲染与占位宽度计算：长命中、多行、ANSI 转义密集。
		"long-hit":          func(n int) []byte { return []byte("password=" + strings.Repeat("A", n)) },
		"long-hit-wide":     func(n int) []byte { return []byte("password=" + strings.Repeat("中", n/3)) },
		"long-hit-escapes":  func(n int) []byte { return []byte("password=" + strings.Repeat("\x1b[1mab\x1b[0m", n/12)) },
		"many-hit-lines":    func(n int) []byte { return repeatTo("password=hunter22\r\n", n) },
		"many-hit-ansi":     func(n int) []byte { return repeatTo("\x1b[31mpassword=\x1b[0mhunter22 ", n) },
		"ansi-dense-no-hit": func(n int) []byte { return repeatTo("\x1b[32mhello\x1b[0m ", n) },
		"osc-long-payload":  func(n int) []byte { return []byte("\x1b]0;" + strings.Repeat("token=abcdefgh ", n/15) + "\x07") },
		"osc-payloads":      func(n int) []byte { return repeatTo("\x1b]0;token=abcdefgh\x07", n) },
		"pem-multiline": func(n int) []byte {
			return []byte("-----BEGIN RSA PRIVATE KEY-----\r\n" + strings.Repeat("MIIEowIBAAKCAQEA\r\n", n/18) + "-----END RSA PRIVATE KEY-----")
		},
		"kelvin-hits-ansi":  func(n int) []byte { return repeatTo("\x1b[1mto"+kelvin+"en=abcdef12\x1b[0m\r\n", n) },
		"truncated-escapes": func(n int) []byte { return repeatTo("\x1b[\x1b]\x1bP", n) },
	}
	sizes := []int{64 << 10, 128 << 10, 256 << 10}
	for name, mk := range shapes {
		var prev int64
		var line []string
		for i, size := range sizes {
			var wc workCounter
			terminalDirty(mk(size), &wc)
			if wc.units <= 0 {
				t.Fatalf("%s: %dKB 没有记到任何工作量，计数没接上", name, size>>10)
			}
			line = append(line, fmt.Sprintf("%dKB=%d", size>>10, wc.units))
			if i > 0 && wc.units > 3*prev {
				t.Errorf("%s: 输入放大一倍，工作量从 %d 涨到 %d（%.1f 倍，线性约 2 倍），疑似平方级", name, prev, wc.units, float64(wc.units)/float64(prev))
			}
			prev = wc.units
		}
		t.Logf("%s: %s", name, strings.Join(line, " "))
	}
}

// 复审 r3 P2-3：Go 的 (?i) 把 ſ(U+017F) 当成 s、K(U+212A) 当成 k，预筛不能比正则更严。
// 以下输入 Bytes 都能挡，Terminal 也必须挡。
func TestTerminalMatchesBytesUnderUnicodeCaseFolding(t *testing.T) {
	cases := map[string]string{
		"long-s-secret":         longS + "ecret=CANARYhunter2",
		"kelvin-api-key":        "api_" + kelvin + "ey=CANARYhunter2",
		"kelvin-aws-secret-key": "SecretAccess" + kelvin + "ey=CANARY0123456789",
		"kelvin-token":          "to" + kelvin + "en: CANARYhunter2",
		"long-s-password":       "pa" + longS + longS + "word=CANARYhunter2",
		"long-s-passwd":         "pa" + longS + longS + "wd=CANARYhunter2",
		"kelvin-client-secret":  "client_" + longS + "ecret=CANARYhunter2",
		"cross-line":            longS + "ecret\r\n=\r\nCANARYhunter2",
		"cross-line-value":      "to" + kelvin + "en=\r\n  CANARYhunter2",
		"two-on-one-line":       longS + "ecret=x " + longS + "ecret:\r\nCANARYhunter2",
		"upper-kelvin":          "API_" + kelvin + "EY = CANARYhunter2",
		"aws-long-s":            "aws_" + longS + "ecret_access_key = wJalrXUtnFEMI/K7MDENG/bPxRfiCYCANARYKEY00",
		"after-many-folds":      strings.Repeat(longS+kelvin, 40) + "\r\n" + longS + "ecret=CANARYhunter2",
		"sgr-inside":            "\x1b[1m" + longS + "ecret\x1b[0m=CANARYhunter2",
		"payload-long-s":        "\x1b]0;" + longS + "ecret=CANARYhunter2\x07",
		"payload-kelvin-st":     "\x1b]0;api_" + kelvin + "ey=CANARYhunter2\x1b\\",
		"payload-dcs":           "\x1bP" + "to" + kelvin + "en=CANARYhunter2\x1b\\",
		"payload-osc8-link-url": "\x1b]8;;https://x/?acce" + longS + longS + "_to" + kelvin + "en=CANARYhunter2\x1b\\link\x1b]8;;\x1b\\",
	}
	for name, screen := range cases {
		mustBlockWhatBytesBlocks(t, name, screen)
	}
}
