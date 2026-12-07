package daemon

import (
	"os"
	"strings"
	"testing"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

func openCodeNativeQuestionPane(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("testdata/opencode-question/question-pane.ansi")
	if err != nil {
		t.Fatal(err)
	}
	emu := drainedEmu(t, 100, 45)
	if _, err = emu.Write(raw); err != nil {
		t.Fatal(err)
	}
	s := &ptySession{convVendor: convproj.VendorOpenCode, emu: emu}
	return s.askScreen()
}
func TestOpenCodeNativeQuestionDriver(t *testing.T) {
	screen := openCodeNativeQuestionPane(t)
	qs := []wire.ConvQuestion{{Header: "Preference", Text: "Which option do you prefer: alpha or beta?", Free: true, Options: []wire.ConvQuestionOption{{Index: 0, Label: "alpha", Hint: "Choose alpha."}, {Index: 1, Label: "beta", Hint: "Choose beta."}}}}
	panel, ok := parseOpenCodeAsk(screen)
	if !ok || panel.cursor != 0 || !panel.pageMatches("opencode", qs, 0) {
		t.Fatalf("native pane did not match: %+v\n%s", panel, screen)
	}
	term := &scriptedAskTerm{screen: screen, next: map[string]string{screen + "\x00\r": "native form completed"}}
	d := newAskDriver(term, "opencode", qs, []wire.ConvAnswerPick{{Picks: []int{0}}})
	if err := d.run(); err != nil {
		t.Fatal(err)
	}
	if len(term.pressed) != 1 || term.pressed[0] != "\r" {
		t.Fatalf("native submit keys=%q", term.pressed)
	}
	// A stale native question must fail before any key is written.
	changed := strings.ReplaceAll(screen, "alpha or beta?", "changed question?")
	stale := &scriptedAskTerm{screen: changed}
	if err := newAskDriver(stale, "opencode", qs, []wire.ConvAnswerPick{{Picks: []int{0}}}).run(); err == nil || len(stale.pressed) != 0 {
		t.Fatal("stale question drove terminal")
	}
	// Removing the style-derived selection is unsupported, never guessed.
	if _, ok := parseOpenCodeAsk(strings.ReplaceAll(screen, "❯ ", "")); ok {
		t.Fatal("selection guessed from row order")
	}
}
