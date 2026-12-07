// Package redact 提供会话归档的敏感串脱敏。
//
// 用途：会话 transcript（claude jsonl）归档前，daemon 侧上传前脱敏 + relay 侧二次校验，
// 双层把密钥 / token / 密码 / 凭证挡在归档产物之外（jsonl 原档 + md 人读档都过同一套规则）。
//
// 设计取舍：
//   - 只匹配**已知形态**的高确定性密钥（sk-、ghp_、AWS AKIA、Bearer、xoxb-、JWT、url/json 里的
//     password=/secret= 赋值），不做通用高熵猜测——宁可漏挡少数自定义密钥（M2 再补），也绝不把正常
//     代码 / 中文叙述误伤成 ████（误伤会让回放不可读、违「资产留存」初衷）。
//   - 替换成固定占位 [REDACTED]（含密钥种类前缀便于审计追溯「这里曾有个 OpenAI key」），不还原。
//   - 幂等：对已脱敏文本再跑一遍不变（占位串不含敏感形态）。
//
// AC-3 实证：归档产物 grep 查无 sk-xxx / 密码 / token 原串（redact_test.go 覆盖典型形态）。
package redact

import (
	"bytes"
	"regexp"
)

// rule 一条脱敏规则：正则命中后（可选 check 再确认）把第 group 个捕获组换成占位 label，其余原样保留。
// 占位带种类前缀，审计可知「此处曾有某类密钥」。
type rule struct {
	re    *regexp.Regexp
	label string
	group int // 被遮住的捕获组（0 = 整段命中）
	// maskFillOutsideValue marks rules whose non-value syntax accepts Terminal's
	// fill byte. Reusing original matches also requires unchanged gaps: filling
	// outside an original value can otherwise create an entirely new match.
	maskFillOutsideValue bool
	// check 在正则命中后再判一次（RE2 没有前后断言，「值里要有数字」这类条件放在这里）；nil = 命中即算。
	check func(src []byte, m []int) bool
	// hints 是 Terminal 的预筛：全小写字面量，所在行出现其中任一个才可能命中本规则；终端屏幕大而命中少，
	// 绝大多数行不必跑正则。每条规则的正则要求必含其中某个字面量（忽略大小写）。
	hints []string
	multi bool // 命中可能跨行（PEM 私钥块）：预筛通过后整段扫，不按行切
	// gate 是线索出现处的廉价二次预筛（i = 线索位置，n = 线索长度）：不通过的出现处不触发正则。
	// 只能比正则更宽松，不能更严格——放过的由正则和 check 把关，拦下的必须保证正则一定不会命中。
	gate func(plain []byte, i, n int) bool
	// reach 用于正则允许跨行空白的规则（赋值、Bearer、AWS secret 的 \s 包含换行）：给出线索处命中最远能到哪一行的行尾，
	// 扫描范围从线索所在行行首到该位置；ok=false 表示正则必然不会命中。设了 reach 就不再用 gate。
	// 每个线索都单独算一次范围（同一行后面的线索可能比前面的延伸得更远），所以 reach 必须摊还线性：
	// 重复扫描的部分都由 scanner 缓存。
	reach func(sc *scanner, i, n int) (end int, ok bool)
}

func isWordByte(c byte) bool {
	return c == '_' || (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isSpaceByte(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f'
}

func lineEnd(plain []byte, from int, wc *workCounter) int {
	if from >= len(plain) {
		return len(plain)
	}
	if j := wc.indexByte(plain[from:], '\n'); j >= 0 {
		return from + j
	}
	return len(plain)
}

// notAfterWord：线索前一个字节不是单词字符（对应正则开头的 \b；risk-、task-、desk- 里的 sk- 在这里就被拦下）。
func notAfterWord(plain []byte, i, _ int) bool { return i == 0 || !isWordByte(plain[i-1]) }

// scanner 是 reach 用的带缓存扫描器：同一次 hintLines 里，每个线索都要算一次范围，而相邻线索的后续扫描高度重叠
// （一长串 tokentokentoken…、一整行 password=x password=x…）。把「单词字符段的右边界」「该边界之后的判定结果」
// 「行尾位置」缓存下来，总工作量就只与输入长度成线性，而不是线索数 × 后缀长度。
type scanner struct {
	b  []byte
	wc *workCounter // 测试用的工作量计数；生产为 nil

	// 行尾缓存：位置 p 落在 [endFrom, endTo] 内，说明中间没有 \n，行尾就是 endTo。
	endFrom, endTo int
	endOK          bool

	// 单词字符段缓存：位置 p 落在 [runFrom, runTo] 内，说明 [p, runTo) 全是单词字符（或 -），段尾就是 runTo；
	// tail* 是从段尾往后的判定结果（只取决于段尾位置，同一段里的所有线索共用）。
	runFrom, runTo int
	runOK          bool
	tailSet        bool
	tailEnd        int
	tailHit        bool
}

func newScanner(b []byte, wc *workCounter) *scanner { return &scanner{b: b, wc: wc} }

func (s *scanner) lineEnd(p int) int {
	if s.endOK && p >= s.endFrom && p <= s.endTo {
		return s.endTo
	}
	e := lineEnd(s.b, p, s.wc)
	s.endFrom, s.endTo, s.endOK = p, e, true
	return e
}

func (s *scanner) wordRunEnd(p int) int {
	if s.runOK && p >= s.runFrom && p <= s.runTo {
		return s.runTo
	}
	q := p
	for q < len(s.b) && (isWordByte(s.b[q]) || s.b[q] == '-') {
		q++
	}
	s.wc.add(q - p + 1)
	s.runFrom, s.runTo, s.runOK, s.tailSet = p, q, true, false
	return q
}

// assignReach：键名（后面可以接标识符字符，如 passw|ord、secret|_access_key）→ 空白或引号 → : 或 = → 空白（可跨行）→ 值所在行的行尾。
// 与正则 `键名\s*["']?\s*[:=]\s*["']?值` 一一对应，没有长度上限：宽对齐的表格、键值分行的输出都在范围内。
func assignReach(s *scanner, i, n int) (int, bool) {
	p := s.wordRunEnd(i + n)
	if s.tailSet {
		return s.tailEnd, s.tailHit
	}
	b := s.b
	end, hit := 0, false
	q := p
	for q < len(b) && (isSpaceByte(b[q]) || b[q] == '"' || b[q] == '\'') {
		q++
	}
	s.wc.add(q - p + 1)
	if q < len(b) && (b[q] == ':' || b[q] == '=') {
		q++
		qs := q
		for q < len(b) && isSpaceByte(b[q]) {
			q++
		}
		s.wc.add(q - qs + 1)
		end, hit = s.lineEnd(q), true
	}
	s.tailSet, s.tailEnd, s.tailHit = true, end, hit
	return end, hit
}

// bearerReach：Bearer 后至少一个空白（可以是换行：令牌被终端折到下一行），范围到令牌所在行的行尾。
func bearerReach(s *scanner, i, n int) (int, bool) {
	p := i + n
	if p >= len(s.b) || !isSpaceByte(s.b[p]) {
		return 0, false
	}
	ps := p
	for p < len(s.b) && isSpaceByte(s.b[p]) {
		p++
	}
	s.wc.add(p - ps + 1)
	return s.lineEnd(p), true
}

// zeroWidthMask is a reserved, zero-column WORD JOINER placeholder.
const zeroWidthMask = "\u2060"

// valueNotMasked：被遮住的那一组不能全是 *（原文比占位短时，Terminal 用等宽的 * 顶替；
// 再跑一遍不应把它当成新的密钥，否则每次都"有改动"）。
func valueNotMasked(group int) func(src []byte, m []int) bool {
	return func(src []byte, m []int) bool {
		value := src[m[2*group]:m[2*group+1]]
		if bytes.Equal(value, []byte(zeroWidthMask)) {
			return false
		}
		for _, c := range value {
			if c != '*' {
				return true
			}
		}
		return false
	}
}

func hasDigitIn(src []byte, m []int) bool {
	for _, c := range src[m[0]:m[1]] {
		if c >= '0' && c <= '9' {
			return true
		}
	}
	return false
}

// rules 是脱敏规则集（按高确定性密钥形态收敛）。
//
// 顺序无关（各规则匹配域不重叠为主）；赋值类（password=...）放后面，token 形态类放前面。
var rules = []rule{
	// —— OpenAI / Anthropic / 通用 sk- 密钥（sk-、sk-ant-、sk-proj- 等，后跟 ≥16 位 base62/-/_）——
	// 词边界在前、命中里必须带数字（真实 key 都有；与 form.go 同口径）：task-dossier-…、risk-assessment-…、
	// desk-component-… 这类 kebab-case 标识符不是密钥，终端里远比归档正文常见。
	{re: regexp.MustCompile(`\bsk-(?:ant-|proj-|live-|test-)?[A-Za-z0-9_-]{16,}`), label: "[REDACTED:api-key]", check: hasDigitIn, hints: []string{"sk-"}, gate: notAfterWord},
	// —— Stripe / HuggingFace / GitLab 密钥——
	{re: regexp.MustCompile(`\b[sr]k_(?:live|test)_[A-Za-z0-9]{16,}`), label: "[REDACTED:api-key]", hints: []string{"k_live_", "k_test_"}, gate: func(p []byte, i, n int) bool { return i >= 1 && notAfterWord(p, i-1, n) }},
	{re: regexp.MustCompile(`\bhf_[A-Za-z0-9]{30,}`), label: "[REDACTED:hf-token]", hints: []string{"hf_"}, gate: notAfterWord},
	{re: regexp.MustCompile(`\bglpat-[A-Za-z0-9_-]{20,}`), label: "[REDACTED:gitlab-token]", hints: []string{"glpat-"}, gate: notAfterWord},
	// —— GitHub token（ghp_ / gho_ / ghu_ / ghs_ / ghr_ + 36 位，及细粒度 github_pat_）——
	{re: regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{36,}`), label: "[REDACTED:github-token]", hints: []string{"ghp_", "gho_", "ghu_", "ghs_", "ghr_"}},
	{re: regexp.MustCompile(`github_pat_[A-Za-z0-9_]{22,}`), label: "[REDACTED:github-token]", hints: []string{"github_pat_"}},
	// —— Slack token（xoxb- / xoxp- / xoxa- / xoxr-）——
	{re: regexp.MustCompile(`xox[baprs]-[A-Za-z0-9-]{10,}`), label: "[REDACTED:slack-token]", hints: []string{"xox"}},
	// —— AWS Access Key ID（AKIA / ASIA + 16 位大写数字）——
	{re: regexp.MustCompile(`(?:AKIA|ASIA)[A-Z0-9]{16}`), label: "[REDACTED:aws-key]", hints: []string{"akia", "asia"}},
	// —— Google API key（AIza + 35 位）——
	{re: regexp.MustCompile(`AIza[A-Za-z0-9_-]{35}`), label: "[REDACTED:google-key]", hints: []string{"aiza"}},
	// —— JWT（三段 base64url，头部以 eyJ 起；至少 header.payload.sig）——
	{re: regexp.MustCompile(`eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`), label: "[REDACTED:jwt]", hints: []string{"eyj"}},
	// —— 云鸢 / 密钥保管应用自家令牌：智能体令牌 kat_、应用连接码 kcn_、密钥保管应用本机令牌 ktc_、机器令牌 kite_ + 32 位十六进制 ——
	{re: regexp.MustCompile(`\b(?:(?:kat|kcn)_[A-Za-z0-9_-]{20,}|ktc_[A-Za-z0-9_-]{32,})`), label: "[REDACTED:kite-token]", hints: []string{"kat_", "kcn_", "ktc_"}, gate: notAfterWord},
	{re: regexp.MustCompile(`\bkite_[0-9a-f]{32}\b`), label: "[REDACTED:kite-token]", hints: []string{"kite_"}, gate: notAfterWord},
	// —— AWS Secret Access Key：AWS_SECRET_ACCESS_KEY=…（env）、aws_secret_access_key = …（credentials 文件）、"SecretAccessKey": "…"（JSON）。
	//     关键词本身就是强信号，值只要求像 base64 且不短。——
	{re: regexp.MustCompile(`(?i)((?:aws_?)?secret_?access_?key\s*["']?\s*[:=]\s*["']?)([A-Za-z0-9/+=]{16,})`), group: 2, label: "[REDACTED]", hints: []string{"secret"}, reach: assignReach},
	// —— Authorization: Bearer <token>（保留 "Bearer " 前缀语义，仅挡 token 体）——
	{re: regexp.MustCompile(`(?i)(bearer\s+)([A-Za-z0-9._~+/=-]{16,})`), group: 2, label: "[REDACTED:bearer]", hints: []string{"bearer"}, reach: bearerReach},
	// —— URL 内嵌凭据 scheme://user:PASS@host（mysql/postgres/redis/http 等 DSN 通吃）。
	//     保留 scheme://user: 与 @，仅挡口令体。值类排除 []，使占位 [REDACTED] 不被二次命中（幂等）。——
	{re: regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://[^\s:/@]+:)([^\s:/@\[\]]+)(@)`), group: 2, label: "[REDACTED]", check: valueNotMasked(2), maskFillOutsideValue: true, hints: []string{"://"}},
	// —— PEM / OpenSSH / PGP 私钥块：整块连同正文一起遮；屏幕只截到半块（没有 END 行）时，遮住头行和其后连续的 base64 行。——
	{re: regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY(?: BLOCK)?-----(?:[\s\S]*?-----END [A-Z ]*PRIVATE KEY(?: BLOCK)?-----|(?:[ \t│]*\r?\n[ \t│⎿]*[A-Za-z0-9+/=]{16,}[ \t│]*)*)`), label: "[REDACTED:private-key]", hints: []string{"private key"}, multi: true},
	// —— 赋值类：password / passwd / pwd / secret / token / api[-_]?key / access[-_]?token 后跟
	//     = 或 : 或 => 加引号值（json/yaml/url/env 通吃）。保留键名 + 分隔，仅挡值体。
	//     值类排除 []：① 不覆盖前面专项规则已落的 [REDACTED:xxx] 占位（保种类）；② 幂等 + HasSecret 不误报。——
	{re: regexp.MustCompile(`(?i)((?:password|passwd|pwd|secret|token|api[-_]?key|access[-_]?token|client[-_]?secret)\s*["']?\s*[:=]\s*["']?)([^\s"',}&\[\]]{4,})`), group: 2, label: "[REDACTED]", check: valueNotMasked(2),
		hints: []string{"passw", "pwd", "secret", "token", "apikey", "api_key", "api-key"}, reach: assignReach},
}

// replace 把 src 里本规则的命中换成占位，返回新切片；没有命中时返回 src 本身。
func (r rule) replace(src []byte) []byte {
	var out []byte
	last := 0
	for _, m := range r.re.FindAllSubmatchIndex(src, -1) {
		if r.check != nil && !r.check(src, m) {
			continue
		}
		a, b := m[2*r.group], m[2*r.group+1]
		out = append(out, src[last:a]...)
		out = append(out, r.label...)
		last = b
	}
	if out == nil {
		return src
	}
	return append(out, src[last:]...)
}

// matches 报告 src 里是否有本规则的（经 check 确认的）命中。
func (r rule) matches(src []byte) bool {
	for _, m := range r.re.FindAllSubmatchIndex(src, -1) {
		if r.check == nil || r.check(src, m) {
			return true
		}
	}
	return false
}

// Bytes 对一段字节做脱敏（jsonl/md 原文），返回脱敏后副本。
// nil/空入参原样返回。规则逐条 apply（幂等：占位串不含敏感形态，重复跑不变）。
func Bytes(data []byte) []byte {
	if len(data) == 0 {
		return data
	}
	out := data
	for _, r := range rules {
		out = r.replace(out)
	}
	return out
}

// String 对一段字符串做脱敏，语义同 Bytes。
func String(s string) string {
	if s == "" {
		return s
	}
	return string(Bytes([]byte(s)))
}

// HasSecret 报告一段文本是否仍命中任一脱敏规则（relay 二次校验用：脱敏后应为 false）。
// 用于断言「daemon 侧脱敏确实生效」——命中则 relay 强制再脱一遍并告警。
func HasSecret(data []byte) bool {
	for _, r := range rules {
		if r.matches(data) {
			return true
		}
	}
	return false
}

func SafeRequestError(err error) string {
	runes := []rune(String(err.Error()))
	return string(runes[:min(300, len(runes))])
}
