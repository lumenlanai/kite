package convproj

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"github.com/lumenlanai/kite/wire"
)

// perfTick 是回放的一拍：一行新记录产出的全部条目与撤回（撤回写成 {id}，id 属结构字段，脱敏时保留）。
type perfTick struct {
	Items   []wire.ConvItem `json:"items"`
	Retract []perfRetract   `json:"retract,omitempty"`
}

type perfRetract struct {
	ID string `json:"id"`
}

// perfProjection 把样本喂进投影；tail > 0 时最后 tail 行逐行喂，每行产出的增量记为一拍；返回投影、tail 行之前的条目、各拍。
func perfProjection(tb testing.TB, requireMin bool, tail int) (*Projection, []wire.ConvItem, []perfTick) {
	tb.Helper()
	p := os.Getenv("KITE_PERF_SAMPLE")
	if p == "" {
		return nil, nil, nil
	}
	f, err := os.Open(p)
	if err != nil {
		tb.Fatal(err)
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		tb.Fatal(err)
	}
	defer z.Close()
	raw, err := io.ReadAll(z)
	if err != nil {
		tb.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimRight(raw, "\n"), []byte("\n"))
	cut := max(len(lines)-tail, 0)
	projection := New(Options{SessionID: "perf", Vendor: VendorClaude, Epoch: "perf", Pairing: NewPairing()})
	projection.SetSource("sample")
	feeder := NewLineFeeder(projection, 0)
	feeder.Write(append(bytes.Join(lines[:cut], []byte("\n")), '\n'))
	items := make([]wire.ConvItem, 0, len(projection.st.order))
	for _, it := range projection.st.order {
		items = append(items, *it)
	}
	var ticks []perfTick
	if tail > 0 {
		var cur perfTick
		projection.opt.Sink = func(d wire.ConvDelta) {
			if d.Op == wire.ConvOpUpsert && d.Item != nil {
				cur.Items = append(cur.Items, *d.Item)
			} else if d.Op == wire.ConvOpRetract {
				cur.Retract = append(cur.Retract, perfRetract{ID: d.ID})
			}
		}
		for _, line := range lines[cut:] {
			cur = perfTick{}
			feeder.Write(append(line[:len(line):len(line)], '\n'))
			if len(cur.Items)+len(cur.Retract) > 0 {
				ticks = append(ticks, cur)
			}
		}
		projection.opt.Sink = nil
	}
	index := navAllCached(projection.st.order, projection.st.nav)
	if requireMin && (len(projection.st.order) < 10000 || len(index.Entries) < 300) {
		tb.Fatalf("sample too small: items=%d user entries=%d", len(projection.st.order), len(index.Entries))
	}
	return projection, items, ticks
}

// 结构字段白名单：脱敏时原样保留（编码、编号与格式，不含用户内容）。
var perfKeep = map[string]bool{"id": true, "kind": true, "state": true, "status": true, "actionKind": true, "op": true, "turn": true, "endReason": true,
	"noteKind": true, "waitKind": true, "layout": true, "mime": true, "format": true, "deliveredAs": true, "source": true, "vendor": true}

// 代码块起始行的语言标记保留（Markdown 渲染按它选高亮）。
var perfFence = regexp.MustCompile("(?m)^([ \t]*(?:`{3,}|~{3,}))([A-Za-z][A-Za-z0-9_+#.-]{0,19})")

// perfRune 保形脱敏：字母 → x/X，数字 → 0，汉字 → 文，其它非 ASCII → ·；空白与 ASCII 标点原样。
func perfRune(r rune) rune {
	switch {
	case r >= 'a' && r <= 'z':
		return 'x'
	case r >= 'A' && r <= 'Z':
		return 'X'
	case r >= '0' && r <= '9':
		return '0'
	case unicode.Is(unicode.Han, r):
		return '文'
	case unicode.IsSpace(r), r > 0x20 && r < 0x7f:
		return r
	}
	return '·'
}

func perfAnon(s string) string {
	var b strings.Builder
	last := 0
	for _, m := range perfFence.FindAllStringIndex(s, -1) {
		b.WriteString(strings.Map(perfRune, s[last:m[0]]))
		b.WriteString(s[m[0]:m[1]])
		last = m[1]
	}
	b.WriteString(strings.Map(perfRune, s[last:]))
	return b.String()
}

// perfScrub 递归脱敏，并自检：脱敏后只允许 x X 0 文 · 空白与 ASCII 标点（白名单字段与语言标记除外）。
func perfScrub(t testing.TB, v any, key string) any {
	switch x := v.(type) {
	case string:
		if perfKeep[key] {
			return x
		}
		out := perfAnon(x)
		for _, r := range perfFence.ReplaceAllString(out, "$1") {
			if r != 'x' && r != 'X' && r != '0' && r != '文' && r != '·' && !unicode.IsSpace(r) && (r < 0x21 || r > 0x7e || unicode.IsLetter(r) || unicode.IsDigit(r)) {
				t.Fatalf("脱敏后仍残留字符 %q（字段 %s）", r, key)
			}
		}
		return out
	case []any:
		for i := range x {
			x[i] = perfScrub(t, x[i], key)
		}
	case map[string]any:
		for k, e := range x {
			x[k] = perfScrub(t, e, k)
		}
	}
	return v
}

// perfStreamTicks 取最长的一条正文，按 daemon 的合批方式切成 12 个逐步变长的前缀（同一编号、挂在进行中的一轮下），追加为 12 拍。
func perfStreamTicks(t testing.TB, p *Projection, items []wire.ConvItem) []perfTick {
	last, li := (*wire.ConvItem)(nil), -1
	var maxSeq, maxAt int64
	for i := range items {
		if items[i].Kind == wire.ConvKindText && (li < 0 || len(items[i].Text) > len(items[li].Text)) {
			li = i
		}
	}
	for _, it := range p.st.order {
		maxSeq, maxAt = max(maxSeq, it.Seq), max(maxAt, it.At)
		if it.Kind == wire.ConvKindTurn && (last == nil || it.Seq > last.Seq) {
			last = it
		}
	}
	if li < 0 || last == nil {
		t.Fatalf("样本不合格：需要一条正文和至少一轮（最后一轮 %+v）", last)
	}
	// 真实录制的对话是结束后才导出的，最后一轮多半已结束：此时流式拍前先接一个进行中的新轮，流式拍挂在它下面（网页走的仍是进行中轮的流式路径）。
	turn, head := *last, []wire.ConvItem(nil)
	if last.State != wire.ConvTurnRunning {
		turn.ID, turn.Seq, turn.At, turn.StartedAt, turn.State, turn.EndedAt, turn.DurationMs, turn.EndReason = "perf-stream-turn", maxSeq+1, maxAt, maxAt, wire.ConvTurnRunning, 0, 0, ""
		head, maxSeq = []wire.ConvItem{turn}, maxSeq+1
	}
	st, runes := items[li], []rune(items[li].Text)
	st.ID, st.Seq, st.Turn, st.At = "perf-stream", maxSeq+1, turn.ID, maxAt
	var out []perfTick
	for i := 1; i <= 12; i++ {
		st.Text = string(runes[:(len(runes)*i+11)/12])
		out = append(out, perfTick{Items: append(head, st)})
		head = nil
	}
	return out
}

func TestGenPerfFixture(t *testing.T) {
	tail, _ := strconv.Atoi(os.Getenv("KITE_PERF_REPLAY_LINES"))
	p, items, ticks := perfProjection(t, tail == 0, tail)
	if p == nil {
		return
	}
	path := os.Getenv("KITE_PERF_FIXTURE")
	if path == "" {
		t.Fatal("KITE_PERF_FIXTURE is required to write fixture")
	}
	support := wire.ConvSupport{Vendor: VendorClaude, Supported: true}
	raw, err := json.Marshal(webFixture{Scene: "perf-large", Source: "anonymized-native", Support: support, Items: items})
	if tail > 0 {
		if len(items) < 1200 || len(ticks) == 0 {
			t.Fatalf("样本不合格：回放前条目 %d（需 ≥ 1200），回放拍数 %d", len(items), len(ticks))
		}
		ticks = append(ticks, perfStreamTicks(t, p, items)...)
		var body map[string]any
		b, _ := json.Marshal(map[string]any{"items": items, "replay": map[string]any{"ticks": ticks}})
		_ = json.Unmarshal(b, &body)
		body = perfScrub(t, body, "").(map[string]any)
		body["scene"], body["source"], body["support"] = "perf-large", "anonymized-native", support
		raw, err = json.Marshal(body)
	}
	if strings.HasSuffix(path, ".gz") {
		var zb bytes.Buffer
		zw := gzip.NewWriter(&zb)
		if _, werr := zw.Write(raw); werr != nil || zw.Close() != nil {
			t.Fatal("压缩样本失败", werr)
		}
		raw = zb.Bytes()
	}
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	t.Logf("items=%d users=%d ticks=%d bytes=%d", len(items), len(navAllCached(p.st.order, p.st.nav).Entries), len(ticks), len(raw))
}
