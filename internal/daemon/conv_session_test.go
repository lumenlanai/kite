package daemon

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

func waitingOf(items []wire.ConvItem) *wire.ConvItem {
	for i := range items {
		if items[i].Kind == wire.ConvKindWaiting {
			return &items[i]
		}
	}
	return nil
}

func TestClaudeCompactScreenReadsStatusRowOnly(t *testing.T) {
	for _, tt := range []struct {
		sample, status string
		height         int
		want           convproj.CompactScreen
	}{
		{"compact_short_120x40", "Compacting conversation…", 40, convproj.CompactScreenCompacting},
		{"compact_big_120x30", "Garnishing…", 30, convproj.CompactScreenOther},
	} {
		t.Run(tt.sample, func(t *testing.T) {
			stem := filepath.Join("testdata", "term_compact", tt.sample)
			raw, err := os.ReadFile(stem + ".pty")
			if err != nil {
				t.Fatal(err)
			}
			cuts, err := os.ReadFile(stem + ".cuts")
			if err != nil {
				t.Fatal(err)
			}
			emu := drainedEmu(t, 120, tt.height)
			pos := 0
			for _, cut := range strings.Fields(string(cuts)) {
				end, err := strconv.Atoi(cut)
				if err != nil || end <= pos || end > len(raw) {
					t.Fatalf("录制切点 %q 无效：%v", cut, err)
				}
				if _, err := emu.Write(raw[pos:end]); err != nil {
					t.Fatal(err)
				}
				pos = end
				screen := convCanonicalScreen([]byte(convViewport(emu)))
				rows := strings.Split(screen, "\n")
				if _, _, ok := inputBoxRows("claude-code", rows); !ok || !strings.Contains(screen, tt.status) {
					continue
				}
				if got := claudeCompactScreen(screen); got != tt.want {
					t.Fatalf("真实状态屏应识别为 %v，得到 %v：\n%s", tt.want, got, screen)
				}
				// 构造正文行，保留短语和真实帧的输入框。
				for i, row := range rows {
					if strings.Contains(row, tt.status) {
						rows[i] = "Compacting conversation… 是这次要修的字样"
					}
				}
				if got := claudeCompactScreen(strings.Join(rows, "\n")); got != convproj.CompactScreenUnknown {
					t.Fatalf("正文里的字样不应当成状态行：%v", got)
				}
				return
			}
			t.Fatalf("录制里未见输入框与状态 %q 同时出现", tt.status)
		})
	}
}
