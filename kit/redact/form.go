package redact

import (
	"bytes"
	"regexp"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// form.go —— 「这段文字里有没有密钥形态」的拒收判断（行动档案写入用）。
//
// 与 Bytes / HasSecret 的区别：那一对是归档脱敏（宁可多挡，挡了就换占位，回放仍可读）；这里是**拒收**——
// 命中就整段写入失败，所以只认高确定性形态，不能把任务书里正常出现的「token」「password」字样误拒。
// 规则 = 已知密钥形态（与脱敏规则同源）+ PEM 私钥块 + 带明确口令值的赋值（值至少 8 位且不像占位）。
// 样本集 CanarySamples 与密钥金丝雀测试共用：同一份样本既要被这里拒收，也要被脱敏规则挡住。

// formRule：正则命中后还要过 check（nil = 命中即算）。RE2 没有前后断言，边界与「值像不像密钥」放在 check 里判。
type formRule struct {
	kind  string
	re    *regexp.Regexp
	group int // check 看哪个捕获组（0 = 整段命中）
	check func(string) bool
}

var formRules = []formRule{
	// 词边界在前：task-dossier、risk-assessment 这类词里的 sk- 不是密钥；且后面必须带数字（真实 key 都有）。
	{"api-key", regexp.MustCompile(`\bsk-(?:ant-|proj-|live-|test-)?[A-Za-z0-9_-]{16,}`), 0, hasDigit},
	{"stripe-key", regexp.MustCompile(`\b[sr]k_(?:live|test)_[A-Za-z0-9]{16,}`), 0, nil},
	{"hf-token", regexp.MustCompile(`\bhf_[A-Za-z0-9]{30,}`), 0, nil},
	{"gitlab-token", regexp.MustCompile(`\bglpat-[A-Za-z0-9_-]{20,}`), 0, nil},
	// 云鸢自家令牌：智能体凭据 kat_…、生态互联令牌 kcn_…。叙述里单独出现也算（不用等它写成 token=…）。
	{"kite-token", regexp.MustCompile(`\bk(?:at|cn)_[A-Za-z0-9_-]{20,}`), 0, nil},
	{"github-token", regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{36,}|github_pat_[A-Za-z0-9_]{22,})`), 0, nil},
	{"slack-token", regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,}`), 0, hasDigit},
	{"aws-key", regexp.MustCompile(`\b(?:AKIA|ASIA)[A-Z0-9]{16}\b`), 0, nil},
	{"google-key", regexp.MustCompile(`\bAIza[A-Za-z0-9_-]{35}`), 0, nil},
	{"jwt", regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`), 0, nil},
	// Bearer：值必须是 ASCII 且字母数字混排；authentication-middleware 这种纯字母的词不算。
	{"bearer", regexp.MustCompile(`(?i)\bbearer\s+([A-Za-z0-9._~+/=-]{16,})`), 1, mixedAlnum},
	// 云鸢 / 密钥保管应用自家令牌：智能体令牌 kat_、应用连接码 kcn_、密钥保管应用本机令牌 ktc_、机器令牌 kite_ + 32 位十六进制。
	{"kite-token", regexp.MustCompile(`\b(?:(?:kat|kcn|ktc)_[A-Za-z0-9_-]{32,}|kite_[0-9a-f]{32}\b)`), 0, nil},
	// PEM / PGP 私钥块。
	{"private-key", regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY( BLOCK)?-----`), 0, nil},
	// URL 内嵌口令：占位写法（${DB_PASS}、password、xxxx…）放行。
	{"url-credential", regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://[^\s:/@]+:([^\s:/@\[\]]{6,})@`), 1, func(v string) bool { return !placeholderValue(v) }},
	// 赋值：键名是含 secret / key / token / password 的标识符（AWS_SECRET_ACCESS_KEY、DEPLOY_PRIVATE_KEY、auth_token、api_key…）= 值；
	// 值要 ASCII、字母数字混排、不像占位 / 链接 / 版本号（secret: 不算）。
	{"assigned-secret", regexp.MustCompile(`(?i)[a-z0-9_.-]*(?:secret|key|token|password|passwd)[a-z0-9_]*\s*["']?\s*[:=]\s*["']?([^\s"',}&\[\]]{8,})`), 1, func(v string) bool {
		return mixedAlnum(v) && !placeholderValue(v) && !strings.Contains(v, "://") && !versionLike(v)
	}},
	// 中文写法：「密码：Abc12345xyz」「口令是 …」「令牌=…」。值只收 ASCII 可见字符，规则同上。
	{"assigned-secret", regexp.MustCompile(`(?:密码|口令|密钥|秘钥|令牌|通行码)\s*(?:[:：=＝]|是|为)\s*["'“‘「]?([!-~]{8,})`), 1, func(v string) bool {
		return mixedAlnum(v) && !placeholderValue(v) && !strings.Contains(v, "://") && !versionLike(v)
	}},
}

// memberKeyAssignment：laneKey 是成员的名字（字母加数字），字段名里带 key 但不是密钥。
// 只认这一个字段名（前缀只认 lane.），且取值整个是成员名的样子；取值后面粘着别的内容就照常拦。
// 值本身长得像已知令牌的仍由上面按形态的规则拦下。
var (
	memberKeyAssignment = regexp.MustCompile(`(?i)^(?:lane\.)?lane_?key\s*["']?\s*[:=]`)
	memberName          = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

var versionPattern = regexp.MustCompile(`^[vV]?\d+(\.\d+)+([-+_.][A-Za-z0-9.]+)*$`)

// versionLike：1.2.3-rc1 这类版本号不是密钥。
func versionLike(v string) bool { return versionPattern.MatchString(v) }

func hasDigit(s string) bool {
	for _, r := range s {
		if r >= '0' && r <= '9' {
			return true
		}
	}
	return false
}

// mixedAlnum：全是 ASCII 可见字符，且既有字母又有数字。中文叙述、纯单词、纯数字都不算。
func mixedAlnum(s string) bool {
	letter, digit := false, false
	for _, r := range s {
		switch {
		case r > 126 || r < 33:
			return false
		case r >= '0' && r <= '9':
			digit = true
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'):
			letter = true
		}
	}
	return letter && digit
}

// placeholderValue：文档里常见的占位写法（${VAR}、<token>、your-…、xxxx、****、password 这类字面词），不算密钥值。
func placeholderValue(v string) bool {
	lower := strings.ToLower(v)
	switch {
	case strings.HasPrefix(v, "$"), strings.HasPrefix(v, "<"), strings.HasPrefix(v, "{"), strings.HasPrefix(v, "%"),
		strings.HasPrefix(v, "*"), strings.HasPrefix(v, "("), strings.Contains(v, "${"), strings.HasPrefix(lower, "your"), strings.HasPrefix(lower, "example"),
		strings.HasPrefix(lower, "changeme"), strings.HasPrefix(lower, "redacted"):
		return true
	}
	switch lower {
	case "password", "passwd", "secret", "token", "pass", "pwd":
		return true
	}
	return strings.Trim(lower, "x*.-_") == ""
}

// FindSecretForm 报告 data 里是否出现密钥形态；命中返回种类（供审计与错误码），不返回命中的原文。
//
// 扫描前先把文字「还原」成规则能看懂的样子，免得被换个写法就绕过：
//   - 去掉零宽字符（U+200B–U+200D、U+2060、U+FEFF、U+00AD）：sk-proj-ABC​123 这种夹了零宽字符的照样命中；
//   - UTF-16（带 BOM，或每隔一个字节是 NUL 的无 BOM 文本）再解成 UTF-8 多扫一遍（原文照扫，不被解码结果替换）；
//   - 不是文本的内容（二进制）：再把里面连续的可见 ASCII 片段抽出来逐段扫（类似 strings），内嵌的明文令牌也躲不掉。
//
// 压缩包 / 加密内容里的密钥靠这里是看不见的——调用方对这类内容要自己拒收（见 LooksCompressed）。
func FindSecretForm(data []byte) (kind string, found bool) {
	// UTF-16 解码只是**多扫一遍**，原文照扫：否则在文件开头补两个字节的 BOM、或前半段写 UTF-16 后半段接明文，
	// 就能让解码结果变成乱码、整段检查失效。
	if text, ok := decodeUTF16(data); ok {
		if k, f := scanForms(stripInvisible(text)); f {
			return k, true
		}
	}
	if k, f := scanForms(stripInvisible(data)); f {
		return k, true
	}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return scanForms(printableRuns(data))
	}
	return "", false
}

func scanForms(data []byte) (kind string, found bool) {
	for _, r := range formRules {
		for _, m := range r.re.FindAllSubmatch(data, -1) {
			val := m[r.group]
			if r.kind == "assigned-secret" && memberKeyAssignment.Match(m[0]) && memberName.Match(val) {
				continue
			}
			if r.check == nil || r.check(string(val)) {
				return r.kind, true
			}
		}
	}
	return "", false
}

// stripInvisible 去掉零宽字符与软连字符。
func stripInvisible(data []byte) []byte {
	if bytes.IndexByte(data, 0xE2) < 0 && !bytes.Contains(data, []byte{0xC2, 0xAD}) && !bytes.Contains(data, []byte{0xEF, 0xBB, 0xBF}) {
		return data
	}
	if !utf8.Valid(data) {
		return data
	}
	return []byte(strings.Map(func(r rune) rune {
		switch {
		case r >= 0x200B && r <= 0x200D, r == 0x2060, r == 0xFEFF, r == 0x00AD:
			return -1
		}
		return r
	}, string(data)))
}

// decodeUTF16 把 UTF-16 文本解成 UTF-8：带 BOM 的直接认，无 BOM 的按「奇数位或偶数位上大半是 NUL」猜。
func decodeUTF16(data []byte) ([]byte, bool) {
	if len(data) < 4 {
		return nil, false
	}
	var le bool
	switch {
	case data[0] == 0xFF && data[1] == 0xFE:
		le, data = true, data[2:]
	case data[0] == 0xFE && data[1] == 0xFF:
		le, data = false, data[2:]
	default:
		odd, even := 0, 0
		pairs := len(data) / 2
		for i := 0; i+1 < len(data); i += 2 {
			if data[i] == 0 {
				even++
			}
			if data[i+1] == 0 {
				odd++
			}
		}
		switch {
		case odd*10 >= pairs*3 && even == 0:
			le = true
		case even*10 >= pairs*3 && odd == 0:
			le = false
		default:
			return nil, false
		}
	}
	units := make([]uint16, 0, len(data)/2)
	for i := 0; i+1 < len(data); i += 2 {
		if le {
			units = append(units, uint16(data[i])|uint16(data[i+1])<<8)
		} else {
			units = append(units, uint16(data[i])<<8|uint16(data[i+1]))
		}
	}
	return []byte(string(utf16.Decode(units))), true
}

// printableRuns 抽出 data 里连续 8 个以上的可见 ASCII 片段，用换行隔开（词边界规则照常生效）。
func printableRuns(data []byte) []byte {
	var out bytes.Buffer
	start := -1
	flush := func(end int) {
		if start >= 0 && end-start >= 8 {
			out.Write(data[start:end])
			out.WriteByte('\n')
		}
		start = -1
	}
	for i, b := range data {
		if b >= 0x20 && b <= 0x7E {
			if start < 0 {
				start = i
			}
			continue
		}
		flush(i)
	}
	flush(len(data))
	return out.Bytes()
}

// LooksCompressed 判断 data 是不是压缩包 / 压缩流（zip、gzip、bzip2、xz、7z、zstd）。
// 这类内容里的密钥扫描看不见，档案写入要整体拒收，让调用方先解开、只传需要的文本。
func LooksCompressed(data []byte) bool {
	for _, magic := range [][]byte{
		{0x50, 0x4B, 0x03, 0x04}, {0x50, 0x4B, 0x05, 0x06}, {0x1F, 0x8B}, {'B', 'Z', 'h'},
		{0xFD, '7', 'z', 'X', 'Z', 0x00}, {'7', 'z', 0xBC, 0xAF, 0x27, 0x1C}, {0x28, 0xB5, 0x2F, 0xFD},
	} {
		if bytes.HasPrefix(data, magic) {
			return true
		}
	}
	return false
}

// CanarySamples 是各形态的金丝雀样本（全部是虚构值）：行动档案的拒收测试与 E 路的「值不落盘」金丝雀共用。
var CanarySamples = map[string]string{
	"api-key":         "sk-proj-CANARY0123456789abcdefghij",
	"github-token":    "ghp_CANARY0123456789abcdefghijklmnopqrstuv",
	"slack-token":     "xoxb-1234567890-CANARYabcdef",
	"aws-key":         "AKIACANARY0123456789",
	"google-key":      "AIzaCANARY0123456789abcdefghijklmnopqrs",
	"jwt":             "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJjYW5hcnkifQ.CANARYsignature0123",
	"bearer":          "Authorization: Bearer CANARYtoken0123456789abcdef",
	"private-key":     "-----BEGIN RSA PRIVATE KEY-----\nCANARY\n-----END RSA PRIVATE KEY-----",
	"url-credential":  "mysql://root:CANARYpass0123@db:3306/kite",
	"assigned-secret": `{"password": "CANARYhunter2secret"}`,
	"stripe-key":      "sk_live_CANARY0123456789abcdefgh",
	"hf-token":        "hf_CANARY0123456789abcdefghijklmnopq",
	"gitlab-token":    "glpat-CANARY0123456789abcdef",
	"kite-token":      "kat_CANARY0123456789abcdef0123456789abcdef0123456789abcdef0123",
	"kite-token/kcn":  "kcn_Zk3jCANARY0123456789abcdefghijklmnopqrs",
	"kite-token/ktc":  "ktc_AbCdCANARY0123456789abcdefghijklmnopqrs",
	"kite-token/mach": "kite_0123456789abcdef0123456789abcdef",
	// 带「/」后缀的键：同一种形态的另一种写法（环境变量式赋值）；种类取「/」前面的部分。
	"assigned-secret/aws-env":     "AWS_SECRET_ACCESS_KEY=wJalrXUtnFEMICANARY/K7MDENGbPxRfiCY",
	"assigned-secret/private-key": "DEPLOY_PRIVATE_KEY=CANARYabcd1234efgh5678",
	"assigned-secret/star-key":    "STRIPE_KEY: CANARY9876zyxw5432vuts",
}
