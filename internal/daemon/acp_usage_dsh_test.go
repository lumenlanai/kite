package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// relay 声明了 model.key.v1 之后，DSH 的 projcache 增量记在「键@分档」名下：同一个模型高峰与低谷各占一个桶。
func TestDSHProjcacheUsageEmitsKeyBucket(t *testing.T) {
	home := t.TempDir()
	t.Setenv("DSH_HOME", home)
	dir := filepath.Join(home, "storages", "session_projcache", "sessions")
	// 形态取自本机 DSH 写的 storages/session_projcache/sessions/<id>.json（2026-12-18）。
	totals := `{"record":{"rows":{"tokenUsage":{"val":{"totals":{"uncachedInputTokens":1001000,"outputTokens":300,"cacheReadTokens":9000,"cacheWriteTokens":0}}}}}}`
	if err := errors.Join(os.MkdirAll(dir, 0o700), os.WriteFile(filepath.Join(dir, "native-dsh.json"), []byte(totals), 0o600)); err != nil {
		t.Fatal(err)
	}
	var frames []wire.Frame
	s := &acpSession{vendor: "deepseek-harness", keyOn: func() bool { return true },
		emitTerminal: func(f wire.Frame) bool { frames = append(frames, f); return true }}
	base := wire.Usage{InputTokens: 1000, OutputTokens: 300, CacheReadTokens: 9000}
	// 2026-12-21 是周一：UTC 07:00 在高峰（01–04、06–10），12:00 是低谷。
	for _, at := range []time.Time{time.Date(2026, 12, 21, 7, 0, 0, 0, time.UTC), time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)} {
		(&dshUsageRead{sessionID: "s-dsh", native: "native-dsh", key: "native-dsh@run", base: base, at: at, model: `["deepseek-official","deepseek-flash"]`}).emit(s)
	}
	var got []string
	for _, f := range frames {
		var usage wire.SessionUsage
		if err := f.Decode(&usage); err != nil || usage.Source != wire.UsageSourceDSHProjCache || usage.Usage == nil || usage.Usage.InputTokens != 1000000 {
			t.Fatalf("projcache 用量帧：%+v, %v", usage, err)
		}
		got = append(got, usage.Model)
	}
	if !slices.Equal(got, []string{"deepseek-official/deepseek-flash", "deepseek-official/deepseek-flash@offpeak"}) {
		t.Fatalf("两次读取应各发一帧、高峰与低谷各占一个键桶，实际 %q", got)
	}
}
