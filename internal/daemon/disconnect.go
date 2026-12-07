package daemon

import (
	"errors"
	"io"
	"net"
	"strings"
	"unicode/utf8"

	"github.com/gorilla/websocket"
)

// 断连诊断：把 daemon 出站连接「怎么断的」归类成稳定字符串，
// 搭重连 hello 上报 relay，让云端不必登客户机抓 daemon.log 即可看断连模式。纯函数、便于表格单测。

// maxErrTextBytes 限制上报 relay 的原始 err 文本长度（防膨胀 + 防注入污染结构化日志）。
const maxErrTextBytes = 256

// classifyDisconnect 据断开 err 的类型 + WebSocket close code 把断连原因归成稳定标签。
//
// 归类优先级（从最确定到最兜底，先命中先返回）：
//  1. 鉴权拒绝（errAuthRejected/errMachineRemoved）→ "auth"（非网络断，单列，不该参与退避快恢复）。
//  2. *websocket.CloseError 按 close code（1006 abnormal=代理/中间盒强断，P0-1 头号嫌疑；1009 too_big=
//     PTY 大帧打爆嫌疑）。
//  3. net.Error 且 Timeout()→ "read_timeout"（ReadDeadline 到=pong 没按时回，心跳链路问题，假设 B 嫌疑）。
//  4. 文本兜底（小写 Contains）：conn_reset/broken_pipe/local_closed/eof/dns/dial_timeout/dial_refused/tls。
//  5. 都不命中 → "unknown"。
func classifyDisconnect(err error) string {
	if err == nil {
		return "normal"
	}

	// ① 鉴权拒绝最先判（与网络断本质不同；auth 不该让 Run 把它当「健康连接」复位退避）。
	if errors.Is(err, errAuthRejected) || errors.Is(err, errMachineRemoved) {
		return "auth"
	}

	// ② WebSocket close 帧（relay/中间盒带 close code 关闭）：按 code 细分。
	var ce *websocket.CloseError
	if errors.As(err, &ce) {
		return classifyCloseCode(ce.Code)
	}

	// ③ 超时（ReadDeadline/拨号超时）—— net.Error.Timeout()。dial 阶段的 timeout 也走这（文本兜底另有
	// dial_timeout，但 net.Error 优先给 read_timeout 更准；二者都指向「等不到对端响应」，下游不强区分）。
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "read_timeout"
	}

	// ④ io.EOF（对端无 close 帧直接关半边）。
	if errors.Is(err, io.EOF) {
		return "eof"
	}

	// ⑤ 文本兜底（小写 Contains）：覆盖各平台 syscall / net 错误的常见措辞。
	s := strings.ToLower(err.Error())
	switch {
	case strings.Contains(s, "reset by peer"), strings.Contains(s, "connection reset"):
		return "conn_reset" // 对端/中间盒 RST（P0-1 头号嫌疑之一）
	case strings.Contains(s, "broken pipe"):
		return "broken_pipe" // 本地写已被对端半关的连接
	case strings.Contains(s, "use of closed"):
		return "local_closed" // 本地 teardown 主动关后又用（自身关闭，非网络故障）
	case strings.Contains(s, "eof"):
		return "eof" // 文本里的 EOF（未被 errors.Is 命中的包装）
	case strings.Contains(s, "no such host"):
		return "dns" // DNS 解析失败
	case strings.Contains(s, "i/o timeout"), strings.Contains(s, "timeout"):
		return "dial_timeout" // 拨号/读超时的文本形态（net.Error 没命中时兜底）
	case strings.Contains(s, "refused"):
		return "dial_refused" // 端口拒连（relay 没监听 / 防火墙拒）
	case strings.Contains(s, "tls"), strings.Contains(s, "certificate"), strings.Contains(s, "x509"):
		return "tls" // TLS 握手/证书问题
	default:
		return "unknown"
	}
}

// classifyCloseCode 把 WebSocket close code 映射成稳定标签。
func classifyCloseCode(code int) string {
	switch code {
	case websocket.CloseNormalClosure: // 1000
		return "normal"
	case websocket.CloseGoingAway: // 1001
		return "going_away"
	case websocket.CloseAbnormalClosure: // 1006：无 close 帧异常断（代理/中间盒强断典型，P0-1 头号嫌疑）
		return "abnormal_1006"
	case websocket.CloseMessageTooBig: // 1009：帧超 ReadLimit（PTY 大帧打爆嫌疑）
		return "too_big_1009"
	case websocket.ClosePolicyViolation: // 1008
		return "policy"
	case websocket.CloseProtocolError: // 1002
		return "proto"
	default:
		return "close_" + itoa(code)
	}
}

// itoa 把 close code 转十进制字符串（避免引 strconv 仅为一处；code 恒非负小整数）。
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// sanitizeErrText 把原始 err 文本清洗成可安全上报 relay 的串：
//   - 去控制字符（<0x20 或 ==0x7f → 空格）：防换行/回车污染 relay 结构化日志、防日志注入。
//   - TrimSpace 去首尾空白。
//   - 截断 ≤256 字节（按字节，截后用 ToValidUTF8 修掉被截断在中间的多字节 rune，不留半截乱码）。
//
// nil err → 空串。
func sanitizeErrText(err error) string {
	if err == nil {
		return ""
	}
	s := err.Error()

	// 去控制字符（含 \n \r \t \x00 等）→ 空格，避免污染单行结构化日志。
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(r)
	}
	out := strings.TrimSpace(b.String())

	// 截断 ≤256 字节；若刚好截在多字节 rune 中间，ToValidUTF8 把残块替成空（不留半截乱码）。
	if len(out) > maxErrTextBytes {
		out = out[:maxErrTextBytes]
		if !utf8.ValidString(out) {
			out = strings.ToValidUTF8(out, "")
		}
		out = strings.TrimSpace(out)
	}
	return out
}
