package secretguard

import (
	"bytes"
	"crypto/rand"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	mathrand "math/rand"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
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
	t.Cleanup(func() { g.Close(); _ = g.pool.Close() })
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
	wrapped := allForms(c)["b64"]
	wrapped = wrapped[:23] + "\r\n" + wrapped[23:]
	for _, value := range []string{c, wrapped} {
		pad := strings.Repeat(".", (1<<20)-10)
		out, n := g.Text([]byte(pad + value + "tail"))
		if n != 1 || string(out) != pad+Mask+"tail" {
			t.Fatal("masking failed across the exact window boundary")
		}
	}
	prefix := "retained-window-prefix"
	g.AddTaint("s_1", []byte(prefix))
	pad := strings.Repeat(".", (1<<20)-len(prefix))
	b := pad + prefix + Mask + "tail"
	if out, n := g.TextIn("s_1", []byte(b)); n != 1 || string(out) != pad+Mask+"tail" {
		t.Fatal("continuation record could not match across windows")
	}
	stream := NewSessionStream(g, "s_1")
	out := append(stream.Write([]byte(b)), stream.Flush()...)
	if string(out) != pad+Mask+"tail" {
		t.Fatal("stream failed to mask continuation across windows")
	}

}

func productionShapeGuard(t *testing.T) *Guard {
	t.Helper()
	g := fixedV049Guard(t)
	for i, entry := range v049GuardEntries(t, "covers") {
		g.LoadFile(entry.SessionID, entry.RequestID, entry.Fingerprint)
		value := fmt.Sprintf("KTCANARY-v049-%02d-616a7f2c063b5d19", i) + strings.Repeat("z", i%3*8)
		if out, hits := g.TextIn("another-session", []byte(value)); hits != 1 || string(out) != Mask {
			t.Fatalf("v0.49 fixture entry %d did not match", i)
		}
	}
	for i := 15; i < 30; i++ {
		session := fmt.Sprintf("s_fixture_owner_%02d", i%20)
		req := fmt.Sprintf("r_fixture_%02d", i)
		value := canary() + "\n'\"/\t+猫\u2028" + strings.Repeat("z", i%3*8)
		if _, err := g.Add(session, req, []byte(value)); err != nil {
			t.Fatal(err)
		}
		g.DropValue(req)
	}
	raw, err := json.Marshal(g.Export())
	if err != nil || len(raw) < 40_000 || len(raw) > 200_000 {
		t.Fatalf("production guard fixture is %d bytes: %v", len(raw), err)
	}
	return g
}

const fixedV049TestKey = "v049-fixture-test-key-0123456789"

func fixedV049Guard(t *testing.T) *Guard {
	t.Helper()
	pool := secretmem.NewUnlocked(secretmem.DaemonPoolSize)
	g, err := New(Options{Pool: pool, Key: []byte(fixedV049TestKey), PersistLowEntropy: true})
	if err != nil {
		_ = pool.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { g.Close(); _ = pool.Close() })
	return g
}

func v049GuardEntries(t *testing.T, coversKey string) []ExportEntry {
	t.Helper()
	raw, err := os.ReadFile("testdata/guard-v049.json")
	if err != nil {
		t.Fatal(err)
	}
	var legacy []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &legacy); err != nil || len(legacy) != 15 {
		t.Fatalf("v0.49 fixture must contain 15 recorded entries, got %d: %v", len(legacy), err)
	}
	for _, entry := range legacy {
		delete(entry, "Covers")
		entry[coversKey] = json.RawMessage(`["obsolete-scope"]`)
	}
	raw, err = json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	var entries []ExportEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		t.Fatal(err)
	}
	return entries
}

func TestWritersAndLogLinesDoNotWaitForFingerprintScan(t *testing.T) {
	g := productionShapeGuard(t)
	readMarker := canary()
	if _, err := g.Add("fixture", "marker", []byte(readMarker)); err != nil {
		t.Fatal(err)
	}
	g.DropValue("marker")
	if _, err := g.Add("fixture", "drop-during-scan", []byte(canary())); err != nil {
		t.Fatal(err)
	}
	wait := func(done <-chan struct{}, limit time.Duration, operation string) {
		t.Helper()
		select {
		case <-done:
		case <-time.After(limit):
			t.Fatalf("%s exceeded %s", operation, limit)
		}
	}
	blockNext := func() (func(), <-chan struct{}, func()) {
		reached, release := make(chan struct{}), make(chan struct{})
		var first atomic.Bool
		var once sync.Once
		unblock := func() { once.Do(func() { close(release) }) }
		t.Cleanup(unblock)
		return func() {
			if first.CompareAndSwap(false, true) {
				close(reached)
				<-release
			}
		}, reached, unblock
	}
	scan, scanning, unblock := blockNext()
	g.testHookFPScan = scan
	read := make(chan []byte, 1)
	go func() {
		out, _ := g.TextIn("external", []byte(readMarker+strings.Repeat("ordinary line\n", 1<<14)))
		read <- out
	}()
	wait(scanning, 3*time.Second, "fingerprint scan start")

	newMarker := canary()
	added := make(chan error, 1)
	go func() {
		_, err := g.Add("fixture", "new", []byte(newMarker))
		added <- err
	}()
	select {
	case err := <-added:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("Add waited for a fingerprint reader")
	}
	logLine := []byte(`{"level":"warn","caller":"daemon/relaylink.go:700","msg":"relay 连接断开 / 失败"}`)
	for _, operation := range []struct {
		title string
		run   func()
	}{
		{"DropValue", func() { g.DropValue("drop-during-scan") }},
		{"AddTaint", func() { g.AddTaint("external", []byte("retained-marker")) }},
		{"DropScope", func() { g.DropScope("external") }},
		{"Text", func() { _, _ = g.Text(logLine) }},
	} {
		done := make(chan struct{})
		go func() { operation.run(); close(done) }()
		wait(done, 200*time.Millisecond, operation.title)
	}

	publish, publishing, unblockPublish := blockNext()
	g.testHookBeforePublish = publish
	dropped := make(chan struct{})
	go func() {
		g.DropValue("new")
		close(dropped)
	}()
	wait(publishing, 3*time.Second, "DropValue before publication")
	if out, n := g.Text([]byte(newMarker)); n == 0 || bytes.Contains(out, []byte(newMarker)) {
		t.Fatal("exact form disappeared before index publication")
	}
	unblockPublish()
	wait(dropped, 3*time.Second, "DropValue completion")

	closed := make(chan struct{})
	go func() { g.Close(); close(closed) }()
	select {
	case <-closed:
		t.Fatal("Close returned while a reader still held the key")
	case <-time.After(40 * time.Millisecond):
	}
	unblock()
	select {
	case out := <-read:
		if bytes.Contains(out, []byte(readMarker)) {
			t.Fatal("reader lost its fingerprint during Close")
		}
	case <-time.After(8 * time.Second):
		t.Fatal("fingerprint scan did not finish")
	}
	wait(closed, 3*time.Second, "Close after reader")
	if g.pool.Live() != 0 {
		t.Fatal("Close left live locked buffers")
	}

	tailGuard := newGuard(t, true)
	if _, err := tailGuard.Add("fixture", "tail", []byte(newMarker)); err != nil {
		t.Fatal(err)
	}
	tailGuard.DropValue("tail")
	stream := NewSessionStream(tailGuard, "external")
	if out := stream.Write([]byte(newMarker[:12])); len(out) != 0 {
		t.Fatal("fingerprint-only stream released its incomplete tail")
	}
	if out := append(stream.Write([]byte(newMarker[12:])), stream.Flush()...); string(out) != Mask {
		t.Fatal("stream failed to mask the completed value")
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
	if g.Holds("sr_1") || g.Shape().Entries != 1 {
		t.Fatal("会话移除应当只释放值并保留指纹")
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

func TestFingerprintsCoverEveryScopeAcrossFormats(t *testing.T) {
	g := newGuard(t, true)
	c := canary()
	read := func(guard *Guard, want bool) {
		t.Helper()
		out, n := guard.TextIn("s_other", []byte("start "+c+" end"))
		if (n > 0) != want || strings.Contains(string(out), c) == want {
			t.Fatalf("fingerprint match=%v, want %v", n > 0, want)
		}
	}
	origins := []string{"owner-A", "owner-B"}
	for _, owner := range origins {
		if _, err := g.Add(owner, owner, []byte(c)); err != nil {
			t.Fatal(err)
		}
		g.DropValue(owner)
	}
	entries := g.Export()
	if entries[0].Fingerprint[0].M == "" || entries[0].Fingerprint[0].M != entries[1].Fingerprint[0].M {
		t.Fatal("equal variants should share their machine prefilter")
	}
	load := func() *Guard {
		keys, err := New(Options{Pool: secretmem.NewUnlocked(secretmem.DaemonPoolSize), Key: g.key.Bytes(), PersistLowEntropy: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { keys.Close(); _ = keys.pool.Close() })
		return keys
	}
	loaded := load()
	for _, e := range entries {
		loaded.LoadFile(e.SessionID, e.RequestID, e.Fingerprint)
	}
	if loaded.Shape().MachineLens == 0 {
		t.Fatal("machine fingerprints disappeared after file round trip")
	}
	read(loaded, true)

	data, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	var withoutPre []struct {
		SessionID   string
		RequestID   string
		Fingerprint []map[string]json.RawMessage
	}
	if err := json.Unmarshal(data, &withoutPre); err != nil {
		t.Fatal(err)
	}
	for _, entry := range withoutPre {
		for _, fp := range entry.Fingerprint {
			if _, ok := fp["p"]; !ok {
				t.Fatal("export omitted the v0.49 prefilter")
			}
			delete(fp, "p")
		}
	}
	data, err = json.Marshal(withoutPre)
	if err != nil {
		t.Fatal(err)
	}
	var machineEntries []ExportEntry
	if err := json.Unmarshal(data, &machineEntries); err != nil {
		t.Fatal(err)
	}
	machineOnly := load()
	for _, entry := range machineEntries {
		machineOnly.LoadFile(entry.SessionID, entry.RequestID, entry.Fingerprint)
	}
	read(machineOnly, true)

	for i, e := range entries {
		other := entries[1-i]
		probe := load()
		probe.LoadFile(e.SessionID, e.RequestID, e.Fingerprint)
		// Load identical prefilter values with the wrong owner for their HMAC.
		probe.LoadFile(other.SessionID, other.RequestID, e.Fingerprint)
		read(probe, true)
		probe.Remove(e.RequestID)
		read(probe, false)
	}

	for _, coversKey := range []string{"covers", "Covers"} {
		legacy := fixedV049Guard(t)
		for _, entry := range v049GuardEntries(t, coversKey) {
			legacy.LoadFile(entry.SessionID, entry.RequestID, entry.Fingerprint)
		}
		if legacy.Shape().LegacyGroups != 15 || legacy.Shape().MachineLens != 0 {
			t.Fatal("recorded file should populate only legacy groups")
		}
		data, err := json.Marshal(legacy.Export())
		if err != nil {
			t.Fatal(err)
		}
		var exported []map[string]json.RawMessage
		if err := json.Unmarshal(data, &exported); err != nil {
			t.Fatal(err)
		}
		for _, entry := range exported {
			if entry["covers"] != nil || entry["Covers"] != nil {
				t.Fatal("retired coverage was written back out")
			}
		}
	}

	g.RemoveSession(origins[0])
	if g.Shape().Entries != 2 || g.Holds(origins[0]) {
		t.Fatal("RemoveSession removed the fingerprint or retained the value")
	}
	g.Remove(origins[1])
	read(g, true)

	for _, scope := range []string{"remote_req", "owner-A"} {
		g.AddTaint(scope, []byte("prefix-fragment"))
	}
	g.DropScope("remote_req")
	checkTaint := func(scope string, want int) {
		t.Helper()
		if _, n := g.TextIn(scope, []byte("prefix-fragment"+Mask)); n != want {
			t.Fatalf("scope %s: continuation hits %d, want %d", scope, n, want)
		}
	}
	checkTaint("remote_req", 0)
	checkTaint("owner-A", 1)
	g.RemoveSession("owner-A")
	checkTaint("owner-A", 0)
	read(g, true)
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

func TestFingerprintScanMatchesEveryOccurrence(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	rng := mathrand.New(mathrand.NewSource(20261220))
	pick := func(alphabet string, n int) string {
		out := make([]byte, n)
		for i := range out {
			out[i] = alphabet[rng.Intn(len(alphabet))]
		}
		return string(out)
	}
	const lower = "abcdefghijklmnopqrstuvwxyz"
	const upper = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	const digits = "0123456789"
	const alnum = lower + upper + digits
	const upperNum = upper + digits
	const hexLower = "0123456789abcdef"
	var pem strings.Builder
	pem.WriteString("-----BEGIN PRIVATE KEY-----\n")
	for pem.Len() < 3072 {
		pem.WriteString(pick(upperNum, 64))
		pem.WriteByte('\n')
	}
	secrets := []struct{ name, value, req string }{
		{"ghp", "ghp_" + pick(alnum, 36), "sr_ghp"},
		{"akia", "AKIA" + pick(upperNum, 16), "sr_akia"},
		{"sk", "sk-" + pick(hexLower, 32), "sr_sk"},
		{"hex64", pick(hexLower, 64), "sr_hex64"},
		{"pem", pem.String(), "sr_pem"},
	}

	newFixed := func(opts Options) *Guard {
		t.Helper()
		pool := secretmem.NewUnlocked(secretmem.DaemonPoolSize)
		opts.Pool, opts.Key = pool, key
		g, err := New(opts)
		if err != nil {
			_ = pool.Close()
			t.Fatal(err)
		}
		t.Cleanup(func() { g.Close(); _ = pool.Close() })
		return g
	}
	g := newFixed(Options{PersistLowEntropy: true, ExactMaxLen: 2048})
	for _, s := range secrets {
		if _, err := g.Add("s_guard", s.req, []byte(s.value)); err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range secrets {
		g.DropValue(s.req)
	}

	formNames := []string{"raw", "b64", "b64raw", "b64url", "b32", "hexl", "hexu", "utf16le", "utf16be", "basic-auth", "basic-nl", "off2", "off1"}
	var inserted []string
	items := make([]any, 0, 400)
	for _, s := range secrets {
		forms := allForms(s.value)
		for _, name := range formNames {
			form := forms[name]
			if s.name == "ghp" && name == "b64" {
				half := len(form) / 2
				form = form[:half] + "\r\n" + form[half:]
			}
			inserted = append(inserted, form)
			items = append(items, map[string]any{"t": "片段：" + form + "：结束", "k": "v", "n": len(items)})
		}
	}
	const filler = "这是一段用于对话记录的普通中文内容，模拟真实会话里的短键与正文。"
	for i := len(items); i < 330; i++ {
		items = append(items, map[string]any{"t": filler, "k": "v", "n": i})
	}
	doc, err := json.Marshal(map[string]any{"sessionId": "s_guard", "items": items})
	if err != nil {
		t.Fatal(err)
	}
	out, hits := g.JSON(doc)
	if hits != len(inserted) {
		t.Fatalf("JSON hits = %d, want %d", hits, len(inserted))
	}
	for _, form := range inserted {
		if bytes.Index(out, []byte(form)) >= 0 {
			t.Fatalf("inserted form still present in output (prefix %q)", form[:min(len(form), 24)])
		}
	}

	single := newFixed(Options{PersistLowEntropy: true})
	rawLens := []int{40, 20, 35, 64}
	for i, s := range secrets[:4] {
		var raw []Fingerprint
		for _, fp := range g.Fingerprints(s.req) {
			if fp.Kind == "raw" {
				raw = append(raw, fp)
			}
		}
		if len(raw) != 1 || raw[0].Len != rawLens[i] {
			t.Fatalf("%s raw fingerprints = %+v, want one with len %d", s.name, raw, rawLens[i])
		}
		single.Load("s_guard", s.req, raw)
	}
	probes := 0
	single.testHookFPProbe = func() { probes++ }
	var plain strings.Builder
	for i := 0; i < 800; i++ {
		fmt.Fprintf(&plain, `{"k":"短键","t":"中文对话正文第%d段，记录普通内容。"}`, i)
		if i < 4 {
			plain.WriteString("片段：" + secrets[i].value + "：结束")
		}
	}
	if _, n := single.BytesIn("external", []byte(plain.String())); n != 4 || probes != 4 {
		t.Fatalf("deduplicated body hits=%d probes=%d, want 4 and 4", n, probes)
	}

	short := newFixed(Options{PersistLowEntropy: true, ExactMaxLen: 7})
	if _, err := short.Add("s_short", "sr_short", []byte("abcdefgh")); err != nil {
		t.Fatal(err)
	}
	if out, n := short.TextIn("s_short", []byte("abcdefg")); n != 1 || string(out) != Mask {
		t.Fatalf("seven-byte prefix: out=%q hits=%d, want one mask", out, n)
	}
}
