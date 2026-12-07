package secretguard

import (
	"bytes"
	"crypto/rand"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/lumenlanai/kite/kit/secretmem"
)

func newGuard(t *testing.T, persistLow bool) *Guard {
	t.Helper()
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	g, err := New(Options{Pool: secretmem.NewUnlocked(secretmem.DaemonPoolSize), Key: key, PersistLowEntropy: persistLow})
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func canary() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return "KTCANARY-" + hex.EncodeToString(b)
}

// allForms 列出金丝雀的各种出现形态（独立于 Variants 实现，防止「自己验自己」）。
func allForms(c string) map[string]string {
	u := utf16.Encode([]rune(c))
	le, be := []byte{}, []byte{}
	for _, x := range u {
		le = append(le, byte(x), byte(x>>8))
		be = append(be, byte(x>>8), byte(x))
	}
	forms := map[string]string{
		"raw":        c,
		"b64":        base64.StdEncoding.EncodeToString([]byte(c)),
		"b64raw":     base64.RawStdEncoding.EncodeToString([]byte(c)),
		"b64url":     base64.URLEncoding.EncodeToString([]byte(c)),
		"b32":        base32.StdEncoding.EncodeToString([]byte(c)),
		"hexl":       hex.EncodeToString([]byte(c)),
		"hexu":       strings.ToUpper(hex.EncodeToString([]byte(c))),
		"utf16le":    string(le),
		"utf16be":    string(be),
		"basic-auth": base64.StdEncoding.EncodeToString([]byte("user:" + c)),
		"basic-nl":   base64.StdEncoding.EncodeToString([]byte(c + "\n")),
		"off2":       base64.StdEncoding.EncodeToString([]byte("ab" + c)),
		"off1":       base64.URLEncoding.EncodeToString([]byte("a" + c)),
	}
	return forms
}

func TestEveryFormIsMasked(t *testing.T) {
	g := newGuard(t, true)
	c := canary()
	if _, err := g.Add("s_1", "sr_1", []byte(c)); err != nil {
		t.Fatal(err)
	}
	for name, form := range allForms(c) {
		out, n := g.Text([]byte("前缀 " + form + " 后缀"))
		if n == 0 {
			t.Errorf("%s: 没有命中", name)
			continue
		}
		// 命中后原值的任何 8 字节以上片段都不应残留：
		if bytes.Contains(out, []byte(c[:12])) || bytes.Contains(out, []byte(form)) {
			t.Errorf("%s: 仍有残留 %q", name, out)
		}
		if !bytes.Contains(out, []byte(Mask)) {
			t.Errorf("%s: 没有遮罩", name)
		}
	}
}

func TestShortValuesRejected(t *testing.T) {
	g := newGuard(t, true)
	if _, err := g.Add("s", "r", []byte("short")); err == nil {
		t.Fatal("短于 8 字节应拒收")
	}
}

func TestStreamSplitAcrossWrites(t *testing.T) {
	g := newGuard(t, true)
	c := canary()
	_, _ = g.Add("s_1", "sr_1", []byte(c))
	st := NewStream(g)
	var out []byte
	input := "before " + c + " after"
	for i := 0; i < len(input); i += 5 { // 每次 5 字节
		end := i + 5
		if end > len(input) {
			end = len(input)
		}
		out = append(out, st.Write([]byte(input[i:end]))...)
	}
	out = append(out, st.Flush()...)
	if strings.Contains(string(out), c[:12]) {
		t.Fatalf("分段写入泄露: %q", out)
	}
	if !strings.Contains(string(out), "before "+Mask+" after") {
		t.Fatalf("遮罩位置不对: %q", out)
	}
}

func TestJSONRewrite(t *testing.T) {
	g := newGuard(t, true)
	c := canary()
	_, _ = g.Add("s_1", "sr_1", []byte(c))
	in := fmt.Sprintf(`{"items":[{"text":"do %s now","n":12345678901234567890}],"meta":{"x":"%s"}}`, c, base64.StdEncoding.EncodeToString([]byte(c)))
	out, n := g.JSON([]byte(in))
	if n != 2 || bytes.Contains(out, []byte("KTCANARY")) {
		t.Fatalf("n=%d out=%s", n, out)
	}
	var back map[string]any
	if err := json.Unmarshal(out, &back); err != nil {
		t.Fatalf("改写后不是合法 JSON: %v", err)
	}
	if !bytes.Contains(out, []byte("12345678901234567890")) {
		t.Fatalf("数字被改写: %s", out)
	}
	// 无命中原样返回。
	clean := []byte(`{"a":"b"}`)
	if o, n := g.JSON(clean); n != 0 || &o[0] != &clean[0] {
		t.Fatal("无命中应原样返回同一切片")
	}
}

func TestRemoveSessionZeroes(t *testing.T) {
	g := newGuard(t, true)
	c := canary()
	_, _ = g.Add("s_1", "sr_1", []byte(c))
	g.RemoveSession("s_1")
	if g.Active() {
		t.Fatal("会话移除后不应再有条目")
	}
	if bytes.Contains(g.pool.Backing(), []byte(c)) {
		t.Fatal("池里仍有明文")
	}
}

func TestBufferStringerNeverLeaks(t *testing.T) {
	g := newGuard(t, true)
	c := canary()
	e, _ := g.Add("s_1", "sr_1", []byte(c))
	s := fmt.Sprintf("%v %+v %#v", e, g, e.value)
	if strings.Contains(s, c) {
		t.Fatal("格式化泄露")
	}
}

// E6：值作废（只剩指纹）之后，新起 / 续接的会话仍要补进覆盖范围；否则它的留存按指纹认不出来。
func TestCoverExtendsToFingerprintOnlyEntries(t *testing.T) {
	g := newGuard(t, true)
	c := canary()
	_, _ = g.Add("s_owner", "sr_1", []byte(c))
	g.DropValue("sr_1")
	if g.Holds("sr_1") {
		t.Fatal("值应已作废")
	}
	if !g.Cover("s_resumed") {
		t.Fatal("只留指纹的条目也必须接受新的覆盖会话")
	}
	if out, n := g.TextIn("s_resumed", []byte("前缀 "+c+" 后缀")); n == 0 || strings.Contains(string(out), c) {
		t.Fatalf("续接会话的留存没有被遮：%q (hits=%d)", out, n)
	}
	// 覆盖范围随指纹落盘，daemon 重启后仍然生效。
	exported := g.Export()
	if len(exported) != 1 || !slices.Contains(exported[0].Covers, "s_resumed") {
		t.Fatalf("覆盖范围没有随指纹导出：%+v", exported)
	}
}

// E9：不能为低熵值持久化指纹时，取件前就要知道（由取件路径以 guard_unavailable 收掉）。
func TestCanPersistReflectsKeyringAvailability(t *testing.T) {
	degraded := newGuard(t, false)
	if degraded.CanPersist([]byte("short-pass")) {
		t.Fatal("降级为凭证文件时，低熵值不能落盘")
	}
	if !degraded.CanPersist([]byte(canary())) {
		t.Fatal("高熵值在降级时仍可落盘")
	}
	keyring := newGuard(t, true)
	if !keyring.CanPersist([]byte("short-pass")) {
		t.Fatal("钥匙串可用时任何值都可落盘")
	}
	if (*Guard)(nil).CanPersist([]byte("x")) {
		t.Fatal("没有守卫时不能落盘")
	}
}
