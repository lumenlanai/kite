// Package secretguard 生成与匹配 daemon 已交付密钥的文本变体。
//
// 它只做三件事：
//  1. 由一个值生成一组变形（原值、各种编码、转义、UTF-16……），长度不少于 MinVariantLen 的参与过滤；
//  2. 值还在 daemon 手里时按变形做**精确匹配**，值作废（或 daemon 重启）之后改用**带密钥的指纹**匹配；
//  3. 给流式输出（扣住可能是变形前缀的尾巴）、渲染后的文本（含换行 base64）和 JSON 帧提供改写入口。
//
// 命中处一律换成 Mask。遮挡只能尽力而为：编码方式不在清单里、被拆分后再输出、写进文件再发送的值遮不住。
package secretguard

import (
	"bytes"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// MinVariantLen 是参与过滤的变形的最短字节数。这条限制是为了减少误遮挡，不是防猜测的手段。
const MinVariantLen = 8

// Mask 是命中处的替换串。
const Mask = "••••••"

// Variant 是一个值的一种变形。
type Variant struct {
	Kind string
	Data []byte
}

// Variants 返回 value 的全部变形（去重，且都不短于 MinVariantLen）。
//
// 变形里含明文等价物，调用方必须放进锁页池并在用完后清零；这里返回的是堆上的临时切片，
// 调用方拷走后应对 Data 调 clear。
func Variants(value []byte) []Variant {
	var out []Variant
	seen := map[string]bool{}
	add := func(kind string, data []byte) {
		if len(data) < MinVariantLen {
			return
		}
		k := string(data)
		if seen[k] {
			return
		}
		seen[k] = true
		out = append(out, Variant{Kind: kind, Data: append([]byte(nil), data...)})
	}
	add("raw", value)
	// 含换行的值（证书、私钥）：终端把 \n 显示成 \r\n、或者按宽度再折行，原值的形态都对不上。去掉 CR/LF 之后的
	// 形态在去换行的文本里匹配（Guard.Text 与流式过滤都会另按去换行的文本找一遍）。
	if bytes.ContainsAny(value, "\r\n") {
		flat := make([]byte, 0, len(value))
		for _, c := range value {
			if c != '\r' && c != '\n' {
				flat = append(flat, c)
			}
		}
		add("raw-nocrlf", flat)
		clear(flat)
	}

	// base64：标准 / URL 两种字母表，各有带填充与不带填充。
	for _, enc := range []struct {
		kind string
		e    *base64.Encoding
	}{
		{"b64-std", base64.StdEncoding}, {"b64-std-nopad", base64.RawStdEncoding},
		{"b64-url", base64.URLEncoding}, {"b64-url-nopad", base64.RawURLEncoding},
	} {
		add(enc.kind, []byte(enc.e.EncodeToString(value)))
	}

	// 未对齐 base64：值前面补 0 / 1 / 2 字节再编码，取一段不受两端邻居影响的稳定中段。
	// 覆盖 HTTP Basic 认证里的 user:token、带尾随换行的编码等情形。
	for off := 0; off <= 2; off++ {
		padded := append(make([]byte, off), value...)
		first := (off*8 + 5) / 6             // 第一个完全落在值里的字符下标
		last := (8 * (off + len(value))) / 6 // 最后一个完全落在值里的字符的下一个下标
		if last <= first {
			continue
		}
		for _, enc := range []struct {
			kind string
			e    *base64.Encoding
		}{{"b64-std-off", base64.RawStdEncoding}, {"b64-url-off", base64.RawURLEncoding}} {
			s := enc.e.EncodeToString(padded)
			if last > len(s) {
				continue
			}
			add(enc.kind+string(rune('0'+off)), []byte(s[first:last]))
		}
	}

	// base32。
	add("b32", []byte(base32.StdEncoding.EncodeToString(value)))
	add("b32-nopad", []byte(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(value)))

	// hex。
	lower := hex.EncodeToString(value)
	add("hex-lower", []byte(lower))
	add("hex-upper", []byte(strings.ToUpper(lower)))

	// URL 百分号编码（大写 / 小写十六进制；空格写成 + 的一种）。
	add("urlenc", []byte(percentEncode(value, false, false)))
	add("urlenc-lower", []byte(percentEncode(value, true, false)))
	add("urlenc-plus", []byte(percentEncode(value, false, true)))

	// JSON 字符串转义（含 HTML 转义与不含两种；ASCII-only 的 \uXXXX 一种）。
	add("json", jsonEscape(value, false, false))
	add("json-html", jsonEscape(value, true, false))
	add("json-ascii", jsonEscape(value, false, true))

	// shell 单引号 / 双引号转义形式。
	add("sh-single", []byte(strings.ReplaceAll(string(value), "'", `'\''`)))
	add("sh-double", []byte(shellDoubleEscape(string(value))))

	// UTF-16。
	if utf8.Valid(value) {
		u := utf16.Encode([]rune(string(value)))
		le := make([]byte, 0, len(u)*2)
		be := make([]byte, 0, len(u)*2)
		for _, c := range u {
			le = append(le, byte(c), byte(c>>8))
			be = append(be, byte(c>>8), byte(c))
		}
		add("utf16le", le)
		add("utf16be", be)
	}
	return out
}

func isUnreserved(c byte) bool {
	return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' ||
		c == '-' || c == '.' || c == '_' || c == '~'
}

func percentEncode(b []byte, lowerHex, plusForSpace bool) string {
	digits := "0123456789ABCDEF"
	if lowerHex {
		digits = "0123456789abcdef"
	}
	var sb strings.Builder
	for _, c := range b {
		switch {
		case isUnreserved(c):
			sb.WriteByte(c)
		case c == ' ' && plusForSpace:
			sb.WriteByte('+')
		default:
			sb.WriteByte('%')
			sb.WriteByte(digits[c>>4])
			sb.WriteByte(digits[c&15])
		}
	}
	return sb.String()
}

func jsonEscape(b []byte, escapeHTML, asciiOnly bool) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(escapeHTML)
	if err := enc.Encode(string(b)); err != nil {
		return nil
	}
	s := strings.TrimSuffix(buf.String(), "\n")
	s = s[1 : len(s)-1] // 去掉两端的双引号
	if asciiOnly {
		var sb strings.Builder
		for _, r := range s {
			if r < 0x80 {
				sb.WriteRune(r)
				continue
			}
			if r >= 0x10000 {
				r1, r2 := utf16.EncodeRune(r)
				sb.WriteString(`\u` + hex4(uint16(r1)) + `\u` + hex4(uint16(r2)))
				continue
			}
			sb.WriteString(`\u` + hex4(uint16(r)))
		}
		s = sb.String()
	}
	return []byte(s)
}

func hex4(v uint16) string {
	const d = "0123456789abcdef"
	return string([]byte{d[v>>12&15], d[v>>8&15], d[v>>4&15], d[v&15]})
}

func shellDoubleEscape(s string) string {
	var sb strings.Builder
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\', '"', '$', '`':
			sb.WriteByte('\\')
		}
		sb.WriteByte(s[i])
	}
	return sb.String()
}
