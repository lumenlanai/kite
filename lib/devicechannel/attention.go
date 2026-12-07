package devicechannel

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"strconv"
	"strings"
)

// 固件对 attention 帧的接收边界（desk-1.85c core/wire.c 的 desk_receive 与 core/desk.c 的 desk_attention）。
// 固件只要有一条 attention 不合规就整条连接关掉重连，且重连后服务端会原样再发一次，所以这些边界只能由服务端守住：
// 发出去的每一帧都必须落在这里。relay 构造帧和设备模拟器、测试夹具校验帧共用这一份。
const (
	// AttentionMaxItems 单帧最多带几项（固件 DESK_ITEMS）。
	AttentionMaxItems = 9
	// AttentionKeyMax 项 key 的最大字节数（固件 DESK_KEY=96，含结尾 NUL）。
	AttentionKeyMax = 95
	// AttentionLabelMax 项 label 的最大字节数（固件 DESK_LABEL=65，含结尾 NUL）；不得为空。
	AttentionLabelMax = 64
	// AttentionFrameMax 整帧 JSON 的最大字节数（固件接收缓冲 4096，要求严格小于）。
	AttentionFrameMax = 4095
)

// AttentionReasons 固件认得的等待原因；任何别的取值（比如会话在等「问题作答」）都会让固件断线重连。
var AttentionReasons = map[string]bool{"approval": true, "review": true, "menu": true, "prompt": true}

var ErrAttention = errors.New("invalid_attention")

// AttentionChecker 按固件的口径逐帧校验同一条连接上的 attention。它复刻的是固件的**帧接收规则**
// （core/wire.c 的 desk_receive 解析 + core/desk.c 的 desk_attention 字段检查 + runtime_channel.c 的 <4096 字节上限）：
// 整帧只含一个 JSON 对象且被完整消费、所有对象的键不重复、嵌套不超过 8 层、字段名区分大小写、
// rev / count 按「范围内的整数」判断（1.0 合法，1.5 不合法）、同一连接内 rev 严格递增。
//
// 不归它管的：设备当前是否已连接、是否已绑定（desk_attention 里的 d->connected / d->binding 检查）——
// 那是连接状态而不是帧内容，调用方（relay 测试的假设备、sim）只会在已绑定的连接上用它。
// 与编译出来的固件接收器的逐例对照见 firmware_probe_test.go 与 testdata/attention_cases.txt。
type AttentionChecker struct {
	seen bool
	rev  uint64
}

// Accept 返回 nil 表示固件会接受这一帧。
func (c *AttentionChecker) Accept(frame []byte) error {
	if len(frame) == 0 || len(frame) > AttentionFrameMax || bytes.IndexByte(frame, 0) >= 0 || bytes.Contains(frame, []byte(`\u0000`)) {
		return ErrAttention
	}
	if checkJSONShape(frame) != nil {
		return ErrAttention
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(frame, &top) != nil {
		return ErrAttention
	}
	if t, ok := jsonString(top["t"]); !ok || t != "attention" {
		return ErrAttention
	}
	rev, ok := wholeNumber(top["rev"], 9007199254740991)
	if !ok {
		return ErrAttention
	}
	count, ok := wholeNumber(top["count"], math.MaxUint32)
	if !ok {
		return ErrAttention
	}
	var items []json.RawMessage
	if raw := top["items"]; len(raw) == 0 || raw[0] != '[' || json.Unmarshal(raw, &items) != nil {
		return ErrAttention
	}
	if len(items) > AttentionMaxItems || count < uint64(len(items)) || (count > 0 && len(items) == 0) {
		return ErrAttention
	}
	if c.seen && rev <= c.rev {
		return ErrAttention
	}
	seen := map[string]bool{}
	for _, raw := range items {
		var it map[string]json.RawMessage
		if len(raw) == 0 || raw[0] != '{' || json.Unmarshal(raw, &it) != nil {
			return ErrAttention
		}
		key, ok1 := jsonString(it["key"])
		label, ok2 := jsonString(it["label"])
		reason, ok3 := jsonString(it["reason"])
		if !ok1 || !ok2 || !ok3 || !AttentionItemOK(key, label, reason) || seen[key] {
			return ErrAttention
		}
		seen[key] = true
	}
	c.seen, c.rev = true, rev
	return nil
}

// AttentionItemOK 单个等待项能不能被固件接收（不含「同帧内 key 不重复」这一条，那要看整帧）。
// 长度按字节算，不是按字符：一个汉字 3 字节、一个 emoji 4 字节；key / label 里不能有 NUL
// （JSON 里写成 \u0000，固件整帧直接拒收）。
func AttentionItemOK(key, label, reason string) bool {
	return key != "" && len(key) <= AttentionKeyMax && label != "" && len(label) <= AttentionLabelMax && AttentionReasons[reason] &&
		!strings.ContainsRune(key, 0) && !strings.ContainsRune(label, 0)
}

// checkJSONShape：整帧恰好一个对象并被完整消费，所有对象键唯一，容器嵌套不超过 8 层（固件 shallow / unique）。
func checkJSONShape(frame []byte) error {
	dec := json.NewDecoder(bytes.NewReader(frame))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return ErrAttention
	}
	if err := walkJSON(dec, '{', 1); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return ErrAttention
	}
	return nil
}

func walkJSON(dec *json.Decoder, open json.Delim, depth int) error {
	if depth > 8 {
		return ErrAttention
	}
	seen := map[string]bool{}
	for dec.More() {
		if open == '{' {
			kt, err := dec.Token()
			if err != nil {
				return err
			}
			key, _ := kt.(string)
			if seen[key] {
				return ErrAttention
			}
			seen[key] = true
		}
		vt, err := dec.Token()
		if err != nil {
			return err
		}
		if d, ok := vt.(json.Delim); ok {
			if err := walkJSON(dec, d, depth+1); err != nil {
				return err
			}
		}
	}
	_, err := dec.Token() // 收尾的 } 或 ]
	return err
}

func jsonString(raw json.RawMessage) (string, bool) {
	var s string
	if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &s) != nil {
		return "", false
	}
	return s, true
}

// wholeNumber：JSON 数值是不是 [0,max] 内的整数（固件按 double 判断：1.0、1e0 合法，1.5、负数、超界不合法）。
func wholeNumber(raw json.RawMessage, max uint64) (uint64, bool) {
	if len(raw) == 0 || (raw[0] != '-' && (raw[0] < '0' || raw[0] > '9')) {
		return 0, false
	}
	f, err := strconv.ParseFloat(string(raw), 64)
	if err != nil || math.IsInf(f, 0) || math.IsNaN(f) || f < 0 || f > float64(max) || math.Floor(f) != f {
		return 0, false
	}
	return uint64(f), true
}
