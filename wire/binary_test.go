package wire

import (
	"bytes"
	"encoding/base64"
	"testing"
)

// TestBinaryOutputRoundTrip 二进制 output 帧编解码逐字节一致。
func TestBinaryOutputRoundTrip(t *testing.T) {
	cases := []struct {
		name string
		sid  string
		seq  int64
		data []byte
	}{
		{"空 data", "s1", 1, nil},
		{"普通 ASCII", "session-abc", 42, []byte("hello world")},
		{"含 ANSI 转义 + CJK", "s2", 999, []byte("\x1b[2J\x1b[1;1H你好，世界 🌍")},
		{"含 0 字节", "s3", 0, []byte{0x00, 0x01, 0xff, 0x00, 0x7f}},
		{"长 sessionId", string(bytes.Repeat([]byte("a"), 100)), 7, []byte("x")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			enc := EncodeTermOutputBinary(tc.sid, tc.seq, tc.data)
			if typ := BinaryFrameType(enc); typ != BinTermOutput {
				t.Fatalf("帧类型应为 output(0x01)，got 0x%02x", typ)
			}
			sid, seq, data, err := DecodeTermOutputBinary(enc)
			if err != nil {
				t.Fatalf("解码失败：%v", err)
			}
			if sid != tc.sid {
				t.Errorf("sessionId 不一致：got %q want %q", sid, tc.sid)
			}
			if seq != tc.seq {
				t.Errorf("seq 不一致：got %d want %d", seq, tc.seq)
			}
			if !bytes.Equal(data, tc.data) {
				t.Errorf("data 逐字节不一致：got %v want %v", data, tc.data)
			}
		})
	}
}

// TestBinaryInputRoundTrip 二进制 input 帧编解码逐字节一致。
func TestBinaryInputRoundTrip(t *testing.T) {
	sid := "sess-1"
	data := []byte("\x1b[Aecho hi\r")
	enc := EncodeTermInputBinary(sid, data)
	if typ := BinaryFrameType(enc); typ != BinTermInput {
		t.Fatalf("帧类型应为 input(0x02)，got 0x%02x", typ)
	}
	gotSid, gotData, err := DecodeTermInputBinary(enc)
	if err != nil {
		t.Fatalf("解码失败：%v", err)
	}
	if gotSid != sid {
		t.Errorf("sessionId 不一致：got %q want %q", gotSid, sid)
	}
	if !bytes.Equal(gotData, data) {
		t.Errorf("data 逐字节不一致：got %v want %v", gotData, data)
	}
}

// TestBinaryEqualsBase64 同一段字节经「二进制路解码」与「base64 路解码」结果逐字节一致。
// 这是协商回落零回归的根：relay 给二进制 web 发二进制帧 payload、给 base64 web 发 base64(payload)，两端解出
// 的字节必须完全相同。
func TestBinaryEqualsBase64(t *testing.T) {
	payload := []byte("\x1b[31m大量满屏滚动输出\x1b[0m\n" + string(bytes.Repeat([]byte("X"), 50000)))
	sid := "s-eq"
	var seq int64 = 12345

	// 二进制路：编码 → 解码取 payload。
	enc := EncodeTermOutputBinary(sid, seq, payload)
	_, _, binPayload, err := DecodeTermOutputBinary(enc)
	if err != nil {
		t.Fatalf("二进制解码失败：%v", err)
	}

	// base64 路：编码 base64 → 解码。
	b64 := base64.StdEncoding.EncodeToString(payload)
	b64Payload, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatalf("base64 解码失败：%v", err)
	}

	if !bytes.Equal(binPayload, b64Payload) {
		t.Fatal("二进制路与 base64 路解出的字节不一致（违逐字节一致硬验收）")
	}
	if !bytes.Equal(binPayload, payload) {
		t.Fatal("二进制路解出的字节与原始字节不一致")
	}

	// 无膨胀验证：二进制帧体（去头）= 原始字节长；base64 串明显膨胀 ~33%。
	binBodyLen := len(enc) - (3 + len(sid) + 8)
	if binBodyLen != len(payload) {
		t.Errorf("二进制帧体应等于原始字节长（无膨胀）：got %d want %d", binBodyLen, len(payload))
	}
	if len(b64) <= len(payload) {
		t.Errorf("base64 串应膨胀（基线对照）：b64=%d raw=%d", len(b64), len(payload))
	}
}

// TestBinaryDecodeBadFrame 损坏 / 长度不足的二进制帧安全报错，不 panic / 不越界。
func TestBinaryDecodeBadFrame(t *testing.T) {
	bad := [][]byte{
		nil,
		{},
		{0x01},                  // 缺 sidLen
		{0x01, 0x00},            // sidLen 不全
		{0x01, 0x00, 0x05},      // 声明 sid 长 5 但无 sid 字节
		{0x02, 0x00, 0x10, 'a'}, // input：sidLen=16 但只 1 字节
	}
	for i, b := range bad {
		if _, _, _, err := DecodeTermOutputBinary(b); err == nil && BinaryFrameType(b) == BinTermOutput {
			t.Errorf("case %d：损坏 output 帧应报错", i)
		}
		if _, _, err := DecodeTermInputBinary(b); err == nil && BinaryFrameType(b) == BinTermInput {
			t.Errorf("case %d：损坏 input 帧应报错", i)
		}
	}
	// output 帧缺 8B seq（有 sid 无 seq）应报错。
	short := EncodeTermInputBinary("sid", []byte("x")) // input 帧（无 seq），当 output 解会缺 seq
	short[0] = BinTermOutput                           // 篡改类型让它走 output 解码路
	if _, _, _, err := DecodeTermOutputBinary(short); err == nil {
		t.Error("output 帧缺 8B seq 应报错")
	}
}

// TestHasCap 能力集判定（nil 安全）。
func TestHasCap(t *testing.T) {
	if !HasCap([]string{"x", CapTermBinary, "y"}, CapTermBinary) {
		t.Error("应命中 term.binary")
	}
	if HasCap(nil, CapTermBinary) {
		t.Error("nil caps 不应命中")
	}
	if HasCap([]string{"other"}, CapTermBinary) {
		t.Error("无 term.binary 不应命中")
	}
}
