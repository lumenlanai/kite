package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

// 面板比终端高：题面和每个选项说明都折成多行，Claude Code 在 80×24 里原样画出来的字节。面板顶上的
// 分隔线与页签行滚出了屏幕，卡仍要认得出这张面板、对得上钩子题面；面板交出后，历史里那半截旧面板
// 不能让它显得还在（2026-11-06 网页卡停在「正在读取题目」的那一问）。
//
//	main-2.1.318：主屏形态（带历史行），原路径一字不改。
//	fullscreen-2.1.319：全屏、面板比视口高（缺顶解析），另有「差一个字就不按」的反例与 Q1 兜底。
//	fullscreen-2.1.319-drive：出题 → ↓↓↓ → 回车交卷，每按一键喂下一段录制。
func TestClaudeTallQuestionPanelIsAnswerable(t *testing.T) {
	t.Run("wrapped-footer-boundary", func(t *testing.T) {
		footer := "Enter to select · Tab/Arrow keys to navigate · Esc\nto cancel"
		lines := strings.Split(" 4. Chat about this\n"+footer+"\n\n", "\n")
		if start, ok := claudeAskFooterAt(lines, len(lines)-1); !ok || start != 1 {
			t.Fatalf("footer boundary=%d ok=%v", start, ok)
		}
		for _, wrapped := range []string{"Enter to\nselect · Tab/Arrow keys\nto navigate · Esc to\ncancel", strings.ReplaceAll(strings.ReplaceAll(footer, "\n", " "), " ", "\n")} {
			lines := strings.Split(wrapped, "\n")
			if start, ok := claudeAskFooterAt(lines, len(lines)-1); !ok || start != 0 {
				t.Fatalf("wrapped footer boundary=%d ok=%v: %q", start, ok, wrapped)
			}
		}
		driver := &askDriver{vendor: convproj.VendorClaude}
		if askPanelGone(convproj.VendorClaude, footer) || driver.gone(footer) {
			t.Fatal("wrapped footer alone must keep card and driver on the panel")
		}
		for _, screen := range []string{"to cancel", "Enter to select · Tab/Arrow keys to navigate · Esc\n\nto cancel", "Enter to select · Tab/Arrow keys to navigate · Esc\n 4. Chat about this\nto cancel"} {
			lines := strings.Split(screen, "\n")
			if _, ok := claudeAskFooterAt(lines, len(lines)-1); ok {
				t.Fatalf("incomplete or interrupted footer accepted: %q", screen)
			}
		}
	})
	t.Run("review-2.1.322-four-long", func(t *testing.T) {
		// The 80x24 review page is taller than the viewport: its tab row is in
		// neither the viewport nor the scrollback. The title, every item and the
		// Submit / Cancel rows still identify it, and a changed answer still stops.
		for _, size := range []struct {
			name, base, questions string
			cols, rows            uint16
		}{
			{"160x40", "claude-2.1.322-review-four-long-160x40", "claude-2.1.322-review-four-long", 160, 40},
			{"80x24", "claude-2.1.322-review-four-long-80x24", "claude-2.1.322-review-four-long", 80, 24},
			{"50x43", "claude-2.1.327-narrow-50x43", "claude-2.1.327-narrow-50x43", 50, 43},
		} {
			qs := tallPanelQuestions(t, size.questions+".json")
			for _, changed := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/changed=%v", size.name, changed), func(t *testing.T) {
					base := size.base
					raw := tallPanelBytes(t, base+".ansi")
					var cuts []struct {
						Key string `json:"key"`
						End int    `json:"end"`
					}
					if err := json.Unmarshal(tallPanelBytes(t, base+".cuts.json"), &cuts); err != nil {
						t.Fatal(err)
					}
					if len(cuts) != 7 {
						t.Fatalf("cuts=%+v", cuts)
					}
					_, ps, be := newTallPanelRig(t, "review-"+size.name, qs)
					if err := ps.Resize(size.cols, size.rows); err != nil {
						t.Fatal(err)
					}
					feedTallPanel(t, ps, raw[:cuts[0].End])
					item := syncTallPanel(t, ps)
					if !questionCardInfo(item).Answerable {
						t.Fatalf("initial panel not answerable: %+v\n%s", item, ps.askScreen())
					}
					if p, ok := parseClaudeAsk(ps.askScreen()); !ok || !p.pageMatches(convproj.VendorClaude, item.Questions, 0) || size.cols == 50 && len(p.tabs) != len(qs) {
						t.Fatalf("initial questions/tabs/options mismatch: %+v", p)
					}
					answers := []wire.ConvAnswerPick{{Picks: []int{0}}, {Picks: []int{1}}, {Picks: []int{0}}, {Picks: []int{0}}}
					step, pos := 1, cuts[0].End
					be.onWrite = func(key []byte) {
						if step >= len(cuts) || string(key) != cuts[step].Key {
							t.Fatalf("unexpected key %q step=%d", key, step)
						}
						part := raw[pos:cuts[step].End]
						if step == 5 && changed {
							other := []byte("不改")
							part = bytes.ReplaceAll(part, []byte("改：真的等这一轮结束"), other)
						}
						feedTallPanel(t, ps, part)
						if step < 5 {
							page := []int{0, 1, 1, 2, 3}[step]
							if p, ok := parseClaudeAsk(ps.askScreen()); !ok || !p.pageMatches(convproj.VendorClaude, item.Questions, page) || size.cols == 50 && len(p.tabs) != len(qs) {
								t.Errorf("page %d questions/tabs/options mismatch: %+v", page, p)
							}
						}
						if step == 5 && !changed {
							panel, ok := parseClaudeAsk(ps.askScreen())
							if !ok || panel.review == nil || len(panel.review.items) != 4 {
								t.Errorf("review missing: %+v\n%s", panel, ps.askScreen())
							} else {
								for i, it := range panel.review.items {
									if !askSame(it.question, item.Questions[i].Text) || !reviewAnswerHolds(it.answer, item.Questions[i], answers[i]) {
										t.Errorf("review item %d=%+v", i, it)
									}
								}
							}
						}
						pos, step = cuts[step].End, step+1
					}
					res := ps.AnswerConv(wire.ConvAnswer{SessionID: ps.sessionID, WaitID: ps.ask.menuID, RequestID: "review-answer", Answers: answers})
					want := wire.ConvAnswerApplied
					end := len(cuts)
					stopReason := ""
					if changed {
						want = wire.ConvAnswerStopped
						end--
						stopReason = wire.MenuReasonChanged
					}
					current, _ := ps.convProj.QuestionItem(ps.ask.menuID)
					if res.Result != want || stopReason != "" && (res.Reason != wire.ConvReasonStopped || current.Drive == nil || current.Drive.Reason != stopReason) {
						t.Fatalf("result=%+v drive=%+v\n%s", res, current.Drive, ps.askScreen())
					}
					var keys []string
					for _, cut := range cuts[1:end] {
						keys = append(keys, cut.Key)
					}
					if got := tallPanelWrites(be); got != strings.Join(keys, "|") {
						t.Fatalf("keys=%q want=%q", got, keys)
					}
				})
			}
		}
		var old map[string]string
		if err := json.Unmarshal(tallPanelBytes(t, "claude-2.1.310.json"), &old); err != nil {
			t.Fatal(err)
		}
		panel, ok := parseClaudeAsk(old["tabs.review"])
		if !ok || panel.review == nil || len(panel.review.items) != 3 || !panel.review.submitCursor {
			t.Fatalf("old review=%+v", panel)
		}
		for i, want := range [][2]string{{"哪个范围？", "小"}, {"哪些模块？", "流量"}, {"何时发？", "本周"}} {
			if it := panel.review.items[i]; it.question != want[0] || it.answer != want[1] {
				t.Fatalf("old item=%+v", it)
			}
		}
	})
	t.Run("fullscreen-2.1.319-preview", func(t *testing.T) {
		questions := tallPanelQuestions(t, "claude-2.1.319-fullscreen-preview-single.json")
		for _, fixture := range []struct {
			name       string
			cols, rows uint16
			end        int
		}{
			{"claude-2.1.319-fullscreen-preview-single-80x24.ansi", 80, 24, 6326},
			{"claude-2.1.319-fullscreen-preview-single-120x36.ansi", 120, 36, 6823},
			{"claude-2.1.327-preview-wrap-176x38.ansi", 176, 38, 5510},
			{"claude-2.1.327-preview-wrap-80x24.ansi", 80, 24, 4693},
			{"claude-2.1.329-preview-wrap-own-line-80x24.ansi", 80, 24, 4100}, // 第 2 个标签整段折到下一行
		} {
			qs := questions
			var cuts []struct {
				Key string `json:"key"`
				End int    `json:"end"`
			}
			if strings.Contains(fixture.name, "preview-wrap") {
				base := strings.TrimSuffix(fixture.name, ".ansi")
				qs = tallPanelQuestions(t, base+".json")
				if err := json.Unmarshal(tallPanelBytes(t, base+".cuts.json"), &cuts); err != nil || len(cuts) != 2*len(qs)+1 || cuts[0].End != fixture.end {
					t.Fatalf("%s cuts=%+v err=%v", fixture.name, cuts, err)
				}
			}
			_, ps, be := newTallPanelRig(t, fixture.name, qs)
			if err := ps.Resize(fixture.cols, fixture.rows); err != nil {
				t.Fatal(err)
			}
			raw := tallPanelBytes(t, fixture.name)
			feedTallPanel(t, ps, raw[:fixture.end])
			item := syncTallPanel(t, ps)
			if !questionCardInfo(item).Answerable || item.Questions[0].Free || item.Questions[0].Options[0].Preview != qs[0]["options"].([]any)[0].(map[string]any)["preview"] {
				panel, parsed := askParse(convproj.VendorClaude, ps.askScreen())
				t.Fatalf("preview panel %s: %+v parsed=%v panel=%+v\nscreen:\n%s", fixture.name, item, parsed, panel, ps.askScreen())
			}
			if !item.Dismissible || !questionCardInfo(item).Dismissible {
				t.Fatalf("%s old panel should stay dismissible: %+v", fixture.name, item)
			}
			mismatch := append([]wire.ConvQuestion(nil), item.Questions...)
			mismatch[0].Free = true
			if askFirstPageReady(convproj.VendorClaude, ps.askScreen(), mismatch) {
				t.Fatal("preview screen matched a free-text question")
			}
			if len(cuts) > 0 {
				panel, ok := parseClaudeAsk(ps.askScreen())
				if !ok || !panel.preview {
					t.Fatalf("%s preview page not parsed: %+v", fixture.name, panel)
				}
				for k, o := range item.Questions[0].Options {
					if !askSame(panel.rows[k].label, o.Label) || strings.HasPrefix(panel.rows[k].label, " ") {
						t.Fatalf("%s incomplete preview label %d: %+v", fixture.name, k, panel.rows[k])
					}
					mismatch[0] = item.Questions[0]
					mismatch[0].Options = append([]wire.ConvQuestionOption(nil), item.Questions[0].Options...)
					mismatch[0].Options[k].Label += "错字"
					if panel.pageMatches(convproj.VendorClaude, mismatch, 0) {
						t.Fatalf("%s changed wrapped label %d matched", fixture.name, k)
					}
				}
				pos, step := fixture.end, 1
				be.onWrite = func(key []byte) {
					if step >= len(cuts) || string(key) != cuts[step].Key {
						t.Fatalf("%s unexpected key %q step=%d", fixture.name, key, step)
					}
					feedTallPanel(t, ps, raw[pos:cuts[step].End])
					if step < len(cuts)-len(qs) {
						page, parsed := parseClaudeAsk(ps.askScreen())
						if !parsed || !page.preview || !page.pageMatches(convproj.VendorClaude, item.Questions, len(qs)-1) {
							t.Fatalf("%s second preview page: %+v\n%s", fixture.name, page, ps.askScreen())
						}
					}
					pos, step = cuts[step].End, step+1
				}
				answers := []wire.ConvAnswerPick{{Picks: []int{0}}, {Picks: []int{1}}}[2-len(qs):]
				res := ps.AnswerConv(wire.ConvAnswer{SessionID: ps.sessionID, WaitID: ps.ask.menuID, RequestID: "wrapped-preview", Answers: answers})
				if want := map[int]string{1: "\x1b[B|\r", 2: "\r|\x1b[B|\r|\r"}[len(qs)]; res.Result != wire.ConvAnswerApplied || step != len(cuts) || tallPanelWrites(be) != want {
					t.Fatalf("%s drive=%+v step=%d keys=%q\n%s", fixture.name, res, step, tallPanelWrites(be), ps.askScreen())
				}
			}
		}
		raw := tallPanelBytes(t, "claude-2.1.319-fullscreen-preview-single-80x24.ansi")
		_, ps, backend := newTallPanelRig(t, "preview-drive", questions)
		feedTallPanel(t, ps, raw[:6326])
		if item := syncTallPanel(t, ps); !questionCardInfo(item).Answerable {
			t.Fatalf("preview not answerable: %+v", item)
		}
		pos, step := 6326, 0
		backend.onWrite = func(p []byte) {
			ends := []int{6476, 9642}
			if step < len(ends) {
				feedTallPanel(t, ps, raw[pos:ends[step]])
				pos = ends[step]
				step++
			}
		}
		if result := answerTallPanel(ps, "preview-answer", 1); result.Result != wire.ConvAnswerApplied || tallPanelWrites(backend) != "\x1b[B|\r" {
			t.Fatalf("preview answer: %+v %q", result, tallPanelWrites(backend))
		}
		multi := tallPanelQuestions(t, "claude-2.1.319-fullscreen-preview-multi.json")
		_, chatPS, _ := newTallPanelRig(t, "preview-chat", questions)
		feedTallPanel(t, chatPS, tallPanelBytes(t, "claude-2.1.319-fullscreen-preview-single-chat-80x24.ansi")[:8054])
		panel, parsed := askParse(convproj.VendorClaude, chatPS.askScreen())
		if !parsed || panel.cursor < 0 || panel.cursor >= len(panel.rows) || panel.rows[panel.cursor].kind != askRowChat {
			t.Fatalf("chat cursor: %+v", panel)
		}
		_, multiPS, _ := newTallPanelRig(t, "preview-multi", multi)
		feedTallPanel(t, multiPS, tallPanelBytes(t, "claude-2.1.319-fullscreen-preview-multi-80x24.ansi")[:6549])
		multiItem := syncTallPanel(t, multiPS)
		if !questionCardInfo(multiItem).Answerable || !multiItem.Questions[0].Free {
			t.Fatalf("multi: %+v", multiItem)
		}
		for _, option := range multiItem.Questions[0].Options {
			if option.Preview != "" {
				t.Fatal("multi-select leaked preview")
			}
		}
		long := tallPanelQuestions(t, "claude-2.1.319-fullscreen-preview-single.json")
		long[0]["options"].([]any)[0].(map[string]any)["preview"] = strings.Repeat("\x1b[31m"+strings.Repeat("a", 150)+"\n", 60)
		_, longPS, _ := newTallPanelRig(t, "preview-long", long)
		item, ok := longPS.convProj.OpenQuestionItem()
		if !ok {
			t.Fatal("long preview lost question")
		}
		preview := item.Questions[0].Options[0].Preview
		if len(preview) > 4096+3 || strings.Count(preview, "\n") > 40 || !strings.HasSuffix(preview, "…") || strings.Contains(preview, "\x1b") || item.TerminalOnly {
			t.Fatalf("preview truncation: %d %q", len(preview), preview)
		}
		long[0]["options"].([]any)[0].(map[string]any)["preview"] = strings.Repeat("short\n", 60)
		_, linesPS, _ := newTallPanelRig(t, "preview-lines", long)
		linesItem, ok := linesPS.convProj.OpenQuestionItem()
		if !ok || linesItem.TerminalOnly {
			t.Fatal("line-limited preview lost question")
		}
		if got := linesItem.Questions[0].Options[0].Preview; got != strings.Repeat("short\n", 40)+"…" {
			t.Fatalf("preview line limit: %q", got)
		}
	})
	t.Run("main-2.1.318", func(t *testing.T) {
		hook := tallPanelBytes(t, "claude-2.1.318-long-question.json")
		ask := newConvAsk("toolu_tall_panel", json.RawMessage(hook))
		if ask == nil || len(ask.Questions) != 1 {
			t.Fatalf("钩子题面没收下：%+v", ask)
		}
		sup := &ProcSupervisor{ctx: context.Background(), cfg: &Config{}, emit: func(wire.Frame) {}, log: zap.NewNop()}
		ps := newPTYSession(sup, "s-tall-panel", ttySpecFor("claude-code"), "", &promptWriteRecorder{}, 80, 24)
		ps.convVendor = convproj.VendorClaude
		defer closeFixtureEmulator(ps)
		feedTallPanel(t, ps, tallPanelBytes(t, "claude-2.1.318-tall-panel-80x24.ansi"))
		// 卡读屏的同一入口（等待卡核对与作答驱动都读它）。
		screen := ptyAskTerm{s: ps}.read()
		if !askFirstPageReady(convproj.VendorClaude, screen, ask.Questions) {
			t.Fatalf("面板比终端高时没认出来，卡会一直停在读题：\n%s", screen)
		}
		if askPanelGone(convproj.VendorClaude, screen) {
			t.Fatalf("面板还在屏上，却被判成已消失：\n%s", screen)
		}
		// 交出答案后 Claude 把面板换成回执：可见屏上已没有面板，历史里还留着它的上半截。
		feedTallPanel(t, ps, []byte("\x1b[2J\x1b[H● User answered Claude's questions:\r\n  ⎿  · Copilot → 先拿掉 copilot 的真机用例\r\n"))
		after := ptyAskTerm{s: ps}.read()
		if !askPanelGone(convproj.VendorClaude, after) {
			t.Fatalf("面板已交出，历史里的旧半截不该让它显得还在：\n%s", after)
		}
		if _, ok := askParse(convproj.VendorClaude, after); ok {
			t.Fatalf("屏上已没有面板，不该再解析出一张：\n%s", after)
		}
	})

	t.Run("fullscreen-2.1.319", func(t *testing.T) {
		screen := tallPanelBytes(t, "claude-2.1.319-fullscreen-tall-panel-80x24.ansi")
		qs := tallPanelQuestions(t, "claude-2.1.319-fullscreen-long-question.json")
		_, ps, _ := newTallPanelRig(t, "tall-panel", qs)
		feedTallPanel(t, ps, screen)
		if item := syncTallPanel(t, ps); !questionCardInfo(item).Answerable {
			t.Fatalf("面板比终端高时卡仍不可答：%+v", item)
		}
		// 反例一：钩子第 2 个选项的说明改一个字 —— 一个键都不按。
		hint := tallPanelQuestions(t, "claude-2.1.319-fullscreen-long-question.json")
		opt := hint[0]["options"].([]any)[1].(map[string]any)
		opt["description"] = flipLastRune(opt["description"].(string))
		_, psHint, beHint := newTallPanelRig(t, "tall-hint", hint)
		feedTallPanel(t, psHint, screen)
		assertTallPanelRefused(t, psHint, beHint, "tall-hint-answer")
		// ④ Q1：认不出的 Claude 卡满 4 秒转成极客模式兜底，一对上又会回到可答。
		psHint.convMu.Lock()
		psHint.ask.proven = false
		psHint.ask.unmatchedSince = time.Now().Add(-5 * time.Second)
		psHint.convMu.Unlock()
		if item := syncTallPanel(t, psHint); !item.TerminalOnly || questionCardInfo(item).Answerable {
			t.Fatalf("认不出的 Claude 卡满 4 秒应转成兜底：%+v", item)
		}
		_, emptyPS, _ := newTallPanelRig(t, "empty-prompt", qs)
		emptyPS.convProj = convproj.New(convproj.Options{SessionID: emptyPS.sessionID, Vendor: convproj.VendorClaude, Version: "test", Epoch: "empty"})
		user := []byte(`{"type":"user","uuid":"empty-user","timestamp":"2026-11-06T13:00:00Z","message":{"role":"user","content":"Question"}}`)
		emptyPS.convProj.FeedBatchNoDefer([]convproj.Line{{Data: user, Off: 0, End: int64(len(user)) + 1}}, time.Now().UnixMilli())
		if !emptyPS.convProj.OpenQuestion(convproj.QuestionSpec{ToolUseID: "empty-question"}) {
			t.Fatal("could not open question without body")
		}
		emptyPS.ask = &askCard{menuID: "q:empty-question", unmatchedSince: time.Now().Add(-5 * time.Second)}
		feedTallPanel(t, emptyPS, screen)
		if item := syncTallPanel(t, emptyPS); !item.TerminalOnly || questionCardInfo(item).Answerable {
			t.Fatalf("empty question fallback: %+v", item)
		}
		// 反例二：题面最后一句改一个字。
		prompt := tallPanelQuestions(t, "claude-2.1.319-fullscreen-long-question.json")
		prompt[0]["question"] = flipLastRune(prompt[0]["question"].(string))
		_, psPrompt, bePrompt := newTallPanelRig(t, "tall-prompt", prompt)
		feedTallPanel(t, psPrompt, screen)
		assertTallPanelRefused(t, psPrompt, bePrompt, "tall-prompt-answer")
	})

	t.Run("fullscreen-2.1.319-drive", func(t *testing.T) {
		raw := tallPanelBytes(t, "claude-2.1.319-fullscreen-tall-panel-drive-80x24.ansi")
		var marks map[string]int
		if err := json.Unmarshal(tallPanelBytes(t, "claude-2.1.319-fullscreen-tall-panel-drive-80x24.marks.json"), &marks); err != nil {
			t.Fatal(err)
		}
		qs := tallPanelQuestions(t, "claude-2.1.319-fullscreen-tall-panel-drive.json")
		_, ps, be := newTallPanelRig(t, "tall-drive", qs)
		feedTallPanel(t, ps, raw[:marks["panel"]])
		if item := syncTallPanel(t, ps); !questionCardInfo(item).Answerable {
			t.Fatalf("drive 录制第一屏不是可答的：%+v", item)
		}
		// 每按一键喂下一段录制（marks 是累计字节偏移）。
		keys := []string{"\x1b[B", "\x1b[B", "\x1b[B", "\r"}
		until := []int{marks["after_down1"], marks["after_down2"], marks["after_down3"], marks["answered"]}
		pos, step := marks["panel"], 0
		be.onWrite = func(p []byte) {
			if step >= len(keys) {
				return
			}
			if string(p) != keys[step] {
				t.Fatalf("第 %d 步按键是 %q，期望 %q", step+1, p, keys[step])
			}
			feedTallPanel(t, ps, raw[pos:until[step]])
			pos, step = until[step], step+1
		}
		if res := answerTallPanel(ps, "tall-drive", 3); res.Result != wire.ConvAnswerApplied {
			t.Fatalf("第 4 项没答上：%+v\n%s", res, ps.askScreen())
		}
		if writes := tallPanelWrites(be); writes != "\x1b[B|\x1b[B|\x1b[B|\r" {
			t.Fatalf("写进终端的字节应恰好是 3 次下移加 1 次回车：%q", writes)
		}
		// 交卷后回执里重印的题面（5 格缩进、没有竖框和页脚）不能让它显得还在。
		screen := ps.askScreen()
		if !askPanelGone(convproj.VendorClaude, screen) {
			t.Fatalf("交卷后面板已不在屏上：\n%s", screen)
		}
		if _, ok := askParse(convproj.VendorClaude, screen); ok {
			t.Fatalf("交卷后不该再解析出一张面板：\n%s", screen)
		}
		// T8：多题内容雷同时不猜（第二题只改题头）。
		twin := map[string]any{}
		maps.Copy(twin, qs[0])
		twin["header"] = "另一个题头"
		_, twinPS, _ := newTallPanelRig(t, "tall-twin", []map[string]any{qs[0], twin})
		feedTallPanel(t, twinPS, raw[:marks["panel"]])
		if item := syncTallPanel(t, twinPS); questionCardInfo(item).Answerable {
			t.Fatalf("两题内容雷同时不该猜是哪一题：%+v", item)
		}
	})

	// Claude Code 2.1.353 改版后的真实录屏：新版页签行、题干行、页脚、Type something else 与 Submit 页。
	t.Run("claude-2.1.353-panels", func(t *testing.T) {
		type panelCut struct {
			Key string `json:"key"`
			End int    `json:"end"`
		}
		readCuts := func(name string) []panelCut {
			t.Helper()
			var cuts []panelCut
			if err := json.Unmarshal(tallPanelBytes(t, name+".cuts.json"), &cuts); err != nil {
				t.Fatal(err)
			}
			return cuts
		}
		for _, fixture := range []struct {
			name       string
			cols, rows uint16
			multi      bool
		}{
			{"claude-2.1.353-single-80x24", 80, 24, false},
			{"claude-2.1.353-single-160x40", 160, 40, false},
			{"claude-2.1.353-multi-80x24", 80, 24, true},
			{"claude-2.1.353-multi-160x40", 160, 40, true},
		} {
			t.Run(fixture.name, func(t *testing.T) {
				qs := tallPanelQuestions(t, fixture.name+".json")
				raw := tallPanelBytes(t, fixture.name+".ansi")
				if fixture.name == "claude-2.1.353-single-80x24" || fixture.multi {
					cuts := readCuts(fixture.name)
					if len(cuts) != map[bool]int{false: 2, true: 7}[fixture.multi] {
						t.Fatalf("cuts=%+v", cuts)
					}
					raw = raw[:cuts[0].End]
				}
				_, ps, _ := newTallPanelRig(t, fixture.name, qs)
				if err := ps.Resize(fixture.cols, fixture.rows); err != nil {
					t.Fatal(err)
				}
				feedTallPanel(t, ps, raw)
				item := syncTallPanel(t, ps)
				panel, ok := parseClaudeAsk(ps.askScreen())
				free := panel.rowOf(askRowFree)
				if !questionCardInfo(item).Answerable || !ok || !panel.pageMatches(convproj.VendorClaude, item.Questions, 0) ||
					len(panel.tabs) != 0 || panel.cursor != 0 || free < 0 || !isFreeTextPlaceholder(panel.rows[free].label) ||
					item.Dismissible || questionCardInfo(item).Dismissible || panel.multi != fixture.multi {
					t.Fatalf("%s panel: item=%+v ok=%v panel=%+v\n%s", fixture.name, item, ok, panel, ps.askScreen())
				}
				if fixture.multi {
					// 多选：三个选项都没勾，自由填写行也带勾选框，最后一行是 Submit。
					last := len(panel.rows) - 1
					if free != last-1 || panel.rows[last].kind != askRowSubmit || panel.optionRow(2) != 2 {
						t.Fatalf("%s multi rows: %+v", fixture.name, panel.rows)
					}
					for _, row := range panel.rows {
						if row.checked {
							t.Fatalf("%s multi row checked: %+v", fixture.name, panel.rows)
						}
					}
					return
				}
				if native := claudePanel([]byte(ps.askScreen())); !native.present || !native.ok || native.kind != "question" {
					t.Fatalf("%s native panel: %+v", fixture.name, native)
				}
			})
		}
		for _, fixture := range []struct {
			name       string
			cols, rows uint16
		}{
			{"claude-2.1.353-three-tabs-80x24", 80, 24},
			{"claude-2.1.353-three-tabs-160x40", 160, 40},
		} {
			t.Run(fixture.name, func(t *testing.T) {
				qs := tallPanelQuestions(t, fixture.name+".json")
				raw := tallPanelBytes(t, fixture.name+".ansi")
				cuts := readCuts(fixture.name)
				if len(cuts) != 4 {
					t.Fatalf("cuts=%+v", cuts)
				}
				_, ps, _ := newTallPanelRig(t, fixture.name, qs)
				if err := ps.Resize(fixture.cols, fixture.rows); err != nil {
					t.Fatal(err)
				}
				feedTallPanel(t, ps, raw[:cuts[0].End])
				item := syncTallPanel(t, ps)
				panel, ok := parseClaudeAsk(ps.askScreen())
				if !questionCardInfo(item).Answerable || !ok || !panel.pageMatches(convproj.VendorClaude, item.Questions, 0) || len(panel.tabs) != 3 {
					t.Fatalf("%s initial: item=%+v ok=%v panel=%+v\n%s", fixture.name, item, ok, panel, ps.askScreen())
				}
				for k := 1; k < len(cuts); k++ {
					feedTallPanel(t, ps, raw[cuts[k-1].End:cuts[k].End])
					panel, ok := parseClaudeAsk(ps.askScreen())
					if k < len(cuts)-1 {
						if !ok || !panel.pageMatches(convproj.VendorClaude, item.Questions, k) || len(panel.tabs) != 3 {
							t.Fatalf("%s page %d: ok=%v panel=%+v\n%s", fixture.name, k, ok, panel, ps.askScreen())
						}
						continue
					}
					if !ok || panel.review == nil || len(panel.review.items) != 3 || !panel.review.submitCursor || len(panel.tabs) != 3 {
						t.Fatalf("%s submit page: ok=%v panel=%+v\n%s", fixture.name, ok, panel, ps.askScreen())
					}
					for i, it := range panel.review.items {
						if !askSame(it.question, item.Questions[i].Header) || it.answer != "Not answered" {
							t.Fatalf("%s submit item %d: %+v", fixture.name, i, it)
						}
					}
					if native := claudePanel([]byte(ps.askScreen())); !native.present || native.ok {
						t.Fatalf("%s submit page native menu: %+v", fixture.name, native)
					}
				}
			})
		}
		// 新版单选的标签自带 [ ] 前缀、屏上也这样画：不是勾选框，标签保持原文，仍能作答。
		t.Run("single-label-with-box", func(t *testing.T) {
			name := "claude-2.1.353-single-80x24"
			qs := tallPanelQuestions(t, name+".json")
			for _, o := range qs[0]["options"].([]any) {
				o.(map[string]any)["label"] = "[ ] " + o.(map[string]any)["label"].(string)
			}
			raw := tallPanelBytes(t, name+".ansi")[:readCuts(name)[0].End]
			for _, row := range []string{"1. Red", "2. Green", "3. Blue"} {
				raw = bytes.Replace(raw, []byte(row), []byte(row[:3]+"[ ] "+row[3:]), 1)
			}
			_, ps, _ := newTallPanelRig(t, name+"-box", qs)
			feedTallPanel(t, ps, raw)
			item := syncTallPanel(t, ps)
			panel, ok := parseClaudeAsk(ps.askScreen())
			if !questionCardInfo(item).Answerable || !ok || panel.multi || panel.rows[0].label != "[ ] Red" {
				t.Fatalf("boxed single labels: item=%+v ok=%v panel=%+v\n%s", item, ok, panel, ps.askScreen())
			}
		})
		t.Run("type-something-else", func(t *testing.T) {
			name := "claude-2.1.353-free-input-80x24"
			qs := tallPanelQuestions(t, name+".json")
			raw := tallPanelBytes(t, name+".ansi")
			cuts := readCuts(name)
			if len(cuts) != 10 {
				t.Fatalf("cuts=%+v", cuts)
			}
			_, ps, _ := newTallPanelRig(t, name, qs)
			item, ok := ps.convProj.QuestionItem("q:" + name)
			if !ok {
				t.Fatal("question item missing")
			}
			feedTallPanel(t, ps, raw[:cuts[3].End])
			panel, ok := parseClaudeAsk(ps.askScreen())
			free := panel.rowOf(askRowFree)
			if !ok || free < 0 || !isFreeTextPlaceholder(panel.rows[free].label) || panel.cursor != free ||
				!panel.pageMatches(convproj.VendorClaude, item.Questions, 0) {
				t.Fatalf("free row: ok=%v panel=%+v\n%s", ok, panel, ps.askScreen())
			}
			feedTallPanel(t, ps, raw[cuts[3].End:cuts[4].End])
			panel, ok = parseClaudeAsk(ps.askScreen())
			free = panel.rowOf(askRowFree)
			if !ok || free < 0 || panel.rows[free].label != "自定义答案" || panel.cursor != free ||
				!panel.pageMatches(convproj.VendorClaude, item.Questions, 0) || askPanelGone(convproj.VendorClaude, ps.askScreen()) {
				t.Fatalf("typed free row: ok=%v panel=%+v\n%s", ok, panel, ps.askScreen())
			}
		})
	})

	// 2.1.353 录屏驱动作答：单题、三题选到 Submit 页提交、Type something else 自填后再提交。
	t.Run("claude-2.1.353-drive", func(t *testing.T) {
		for _, tc := range []struct {
			name, request string
			answers       []wire.ConvAnswerPick
		}{
			{"claude-2.1.353-single-80x24", "353-single", []wire.ConvAnswerPick{{Picks: []int{0}}}},
			{"claude-2.1.353-submit-80x24", "353-submit", []wire.ConvAnswerPick{{Picks: []int{0}}, {Picks: []int{1}}, {Picks: []int{0}}}},
			{"claude-2.1.353-free-input-80x24", "353-free", []wire.ConvAnswerPick{{Text: "自定义答案"}, {Picks: []int{1}}, {Picks: []int{0}}}},
			{"claude-2.1.353-multi-80x24", "353-multi", []wire.ConvAnswerPick{{Picks: []int{1}}}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				qs := tallPanelQuestions(t, tc.name+".json")
				raw := tallPanelBytes(t, tc.name+".ansi")
				var cuts []struct {
					Key string `json:"key"`
					End int    `json:"end"`
				}
				if err := json.Unmarshal(tallPanelBytes(t, tc.name+".cuts.json"), &cuts); err != nil {
					t.Fatal(err)
				}
				_, ps, be := newTallPanelRig(t, tc.name, qs)
				feedTallPanel(t, ps, raw[:cuts[0].End])
				if item := syncTallPanel(t, ps); !questionCardInfo(item).Answerable {
					t.Fatalf("%s initial: %+v\n%s", tc.name, item, ps.askScreen())
				}
				step := 1
				be.onWrite = func(key []byte) {
					if step >= len(cuts) || string(key) != cuts[step].Key {
						t.Fatalf("%s unexpected key %q step=%d", tc.name, key, step)
					}
					feedTallPanel(t, ps, raw[cuts[step-1].End:cuts[step].End])
					step++
				}
				res := ps.AnswerConv(wire.ConvAnswer{SessionID: ps.sessionID, WaitID: ps.ask.menuID, RequestID: tc.request, Answers: tc.answers})
				var keys []string
				for _, cut := range cuts[1:] {
					keys = append(keys, cut.Key)
				}
				if res.Result != wire.ConvAnswerApplied || step != len(cuts) || tallPanelWrites(be) != strings.Join(keys, "|") ||
					!askPanelGone(convproj.VendorClaude, ps.askScreen()) {
					t.Fatalf("%s drive: result=%+v step=%d/%d keys=%q want=%q\n%s", tc.name, res, step, len(cuts), tallPanelWrites(be), strings.Join(keys, "|"), ps.askScreen())
				}
			})
		}
		// 同题干同选项两页：旧屏重绘延迟时，只有激活页签切到下一题才算翻页。
		tab1 := "  Ask  " + askActiveOpen + "测试" + askActiveClose + "   生产   Submit"
		tab1Done := "  Ask  测试 ✔   " + askActiveOpen + "生产" + askActiveClose + "   Submit"
		askFooter := "  ↑/↓ to navigate · ←/→ to switch · enter to select · esc to cancel"
		body := "\n\n是否启用？\n\n  ❯ 1. 不同意\n     不行\n    2. 同意\n     行\n    3. Type something else\n\n" + askFooter + "\n"
		p1open := tab1 + body
		p1down := strings.Replace(strings.Replace(p1open, "  ❯ 1. 不同意", "    1. 不同意", 1), "    2. 同意", "  ❯ 2. 同意", 1)
		p2open := tab1Done + body
		p2down := strings.Replace(strings.Replace(p2open, "  ❯ 1. 不同意", "    1. 不同意", 1), "    2. 同意", "  ❯ 2. 同意", 1)
		reviewOK := "  Ask  测试 ✔   生产 ✔   Submit\n\n  测试:  同意\n  生产:  同意\n\n  ❯ 1. Submit answers\n    2. Cancel\n\n" + askFooter + "\n"
		twoQ := []wire.ConvQuestion{
			{Header: "测试", Text: "是否启用？", Free: true, Options: []wire.ConvQuestionOption{{Index: 0, Label: "不同意"}, {Index: 1, Label: "同意"}}},
			{Header: "生产", Text: "是否启用？", Free: true, Options: []wire.ConvQuestionOption{{Index: 0, Label: "不同意"}, {Index: 1, Label: "同意"}}},
		}
		pageTerm := &scriptedAskTerm{
			screen: p1open,
			next: map[string]string{
				p1open + "\x00\x1b[B": p1down,
				p1down + "\x00\r":     p2open,
				p2open + "\x00\x1b[B": p2down,
				p2down + "\x00\r":     reviewOK,
				reviewOK + "\x00\r":   "Answered Claude's questions:\n",
			},
			delayOn:    p1down + "\x00\r",
			delayReads: 3,
		}
		if err := newAskDriver(pageTerm, convproj.VendorClaude, twoQ, []wire.ConvAnswerPick{{Picks: []int{1}}, {Picks: []int{1}}}).run(); err != nil {
			t.Fatalf("same-prompt pages: %v keys=%v", err, pageTerm.pressed)
		}
		if got := strings.Join(pageTerm.pressed, "|"); got != "\x1b[B|\r|\x1b[B|\r|\r" {
			t.Fatalf("same-prompt keys=%q", got)
		}
		badTerm := &scriptedAskTerm{screen: strings.Replace(reviewOK, "  测试:  同意", "  测试:  不同意", 1)}
		if err := newAskDriver(badTerm, convproj.VendorClaude, twoQ, []wire.ConvAnswerPick{{Picks: []int{1}}, {Picks: []int{1}}}).submitReview(); err == nil || len(badTerm.pressed) != 0 {
			t.Fatalf("partial option matched: err=%v keys=%v", err, badTerm.pressed)
		}
		// 旧版带页签的单题多选：Submit 回车后先清屏再画核对页。空屏那一帧不算面板消失，仍要核对后再交。
		var old310 map[string]string
		if err := json.Unmarshal(tallPanelBytes(t, "claude-2.1.310.json"), &old310); err != nil {
			t.Fatal(err)
		}
		checked := strings.Replace(old310["multi1.checked"], "☒ 范围", "☒ "+askActiveOpen+"范围"+askActiveClose, 1)
		scopeQ := []wire.ConvQuestion{{Header: "范围", Text: "哪些要进本版？", Multi: true, Free: true, Options: []wire.ConvQuestionOption{{Index: 0, Label: "流量显示"}, {Index: 1, Label: "改名"}, {Index: 2, Label: "文档"}}}}
		blankTerm := &scriptedAskTerm{screen: checked, delayOn: checked + "\x00\r", delayReads: 2, blankWhileDelayed: true, next: map[string]string{
			checked + "\x00\r":                 old310["multi1.review"],
			old310["multi1.review"] + "\x00\r": "Answered Claude's questions:\n",
		}}
		if err := newAskDriver(blankTerm, convproj.VendorClaude, scopeQ, []wire.ConvAnswerPick{{Picks: []int{0}}}).run(); err != nil || strings.Join(blankTerm.pressed, "|") != "\r|\r" {
			t.Fatalf("blank frame before review: err=%v keys=%q", err, blankTerm.pressed)
		}
		oldQ := []wire.ConvQuestion{{Header: "甲方案", Text: "甲方案完整题干", Free: true, Options: []wire.ConvQuestionOption{{Index: 0, Label: "是"}, {Index: 1, Label: "否"}}}}
		oldReview := "←  ☐ 甲方案  ✔ Submit  →\nReview your answers\n\n │ ● 甲方案\n   → 是\n\nReady to submit your answers?\n\n❯ 1. Submit answers\n  2. Cancel\n"
		oldTerm := &scriptedAskTerm{screen: oldReview}
		if err := newAskDriver(oldTerm, convproj.VendorClaude, oldQ, []wire.ConvAnswerPick{{Picks: []int{0}}}).submitReview(); err == nil || len(oldTerm.pressed) != 0 {
			t.Fatalf("old review accepted short header: err=%v keys=%v", err, oldTerm.pressed)
		}
		for _, bad := range []struct {
			name, screen string
			qs           []wire.ConvQuestion
		}{
			{"duplicate", "  Ask  范围 ✔   范围 ✔   Submit\n\n  范围:  是\n  范围:  否\n\n  ❯ 1. Submit answers\n    2. Cancel\n\n" + askFooter + "\n", []wire.ConvQuestion{
				{Header: "范围", Text: "甲的题干", Free: true, Options: []wire.ConvQuestionOption{{Index: 0, Label: "是"}, {Index: 1, Label: "否"}}},
				{Header: "范围", Text: "乙的题干", Free: true, Options: []wire.ConvQuestionOption{{Index: 0, Label: "是"}, {Index: 1, Label: "否"}}},
			}},
			{"truncated", "  Ask  范围 ✔   模块 ✔   Submit\n\n  范围…:  是\n  模块:  否\n\n  ❯ 1. Submit answers\n    2. Cancel\n\n" + askFooter + "\n", []wire.ConvQuestion{
				{Header: "范围", Text: "甲的题干", Free: true, Options: []wire.ConvQuestionOption{{Index: 0, Label: "是"}, {Index: 1, Label: "否"}}},
				{Header: "模块", Text: "乙的题干", Free: true, Options: []wire.ConvQuestionOption{{Index: 0, Label: "是"}, {Index: 1, Label: "否"}}},
			}},
		} {
			term := &scriptedAskTerm{screen: bad.screen}
			if err := newAskDriver(term, convproj.VendorClaude, bad.qs, []wire.ConvAnswerPick{{Picks: []int{0}}, {Picks: []int{0}}}).submitReview(); err == nil || len(term.pressed) != 0 {
				t.Fatalf("%s modern review: err=%v keys=%v", bad.name, err, term.pressed)
			}
		}
	})

	// 面板认不出来但有该提问的钩子事件：按钩子题面开卡（降级为终端作答卡），不再只剩横幅。
	t.Run("claude-2.1.353-hook-fallback", func(t *testing.T) {
		qs := tallPanelQuestions(t, "claude-2.1.353-three-tabs-80x24.json")
		rawQuestions, err := json.Marshal(qs)
		if err != nil {
			t.Fatal(err)
		}
		signal := &convSignal{Kind: "question", AskTool: true, ToolUseID: "hook-fallback", ask: newConvAsk("hook-fallback", rawQuestions)}
		if signal.ask == nil || len(signal.ask.Questions) != len(qs) {
			t.Fatalf("hook questions: %+v", signal.ask)
		}
		// 只预置开轮记录，不预置工具记录：题面必须来自钩子。
		_, ps, _ := newTallPanelRig(t, "hook-fallback", qs)
		ps.convProj = convproj.New(convproj.Options{SessionID: ps.sessionID, Vendor: convproj.VendorClaude, Version: "test", Epoch: "hook-only"})
		ps.ask = nil
		user := []byte(`{"type":"user","uuid":"hook-user","timestamp":"2026-11-06T13:00:00Z","message":{"role":"user","content":"Question"}}`)
		ps.convProj.FeedBatchNoDefer([]convproj.Line{{Data: user, Off: 0, End: int64(len(user)) + 1}}, time.Now().UnixMilli())
		feedTallPanel(t, ps, []byte("? Which color?\r\n  Red\r\n  Green\r\n"))
		ps.convMu.Lock()
		ps.syncQuestionLocked(signal)
		ps.ask.goneSince = time.Now().Add(-convWaitGrace - time.Second)
		ps.syncQuestionLocked(signal)
		ps.convMu.Unlock()
		item, ok := ps.convProj.OpenQuestionItem()
		if !ok || item.MenuID != "q:hook-fallback" || item.State != wire.ConvWaitOpen || len(item.Questions) != len(qs) || !item.TerminalOnly ||
			item.Phase == wire.ConvPhaseLoading || item.Phase == wire.ConvPhaseLeft || questionCardInfo(item).Answerable ||
			item.Dismissible || questionCardInfo(item).Dismissible ||
			item.Questions[0].Text != qs[0]["question"].(string) || item.Questions[0].Options[1].Label != "中" {
			t.Fatalf("hook fallback card: ok=%v item=%+v", ok, item)
		}
		// 识别过的面板随后离开：显示 left，不再回到降级卡。
		singleQs := tallPanelQuestions(t, "claude-2.1.353-single-80x24.json")
		singleJSON, err := json.Marshal(singleQs)
		if err != nil {
			t.Fatal(err)
		}
		singleRaw := tallPanelBytes(t, "claude-2.1.353-single-80x24.ansi")
		var singleCuts []struct {
			Key string `json:"key"`
			End int    `json:"end"`
		}
		if err := json.Unmarshal(tallPanelBytes(t, "claude-2.1.353-single-80x24.cuts.json"), &singleCuts); err != nil {
			t.Fatal(err)
		}
		_, seenPS, _ := newTallPanelRig(t, "seen", singleQs)
		feedTallPanel(t, seenPS, singleRaw[:singleCuts[0].End])
		seenSignal := &convSignal{Kind: "question", AskTool: true, ToolUseID: "seen", ask: newConvAsk("seen", singleJSON)}
		seenPS.convMu.Lock()
		seenPS.syncQuestionLocked(seenSignal)
		seenPS.convMu.Unlock()
		if item := syncTallPanel(t, seenPS); !questionCardInfo(item).Answerable {
			t.Fatalf("seen panel not answerable: %+v", item)
		}
		feedTallPanel(t, seenPS, []byte("\x1b[2J\x1b[HAnswered Claude's questions:\r\n"))
		seenPS.convMu.Lock()
		seenPS.ask.goneSince = time.Now().Add(-convWaitGrace - time.Second)
		seenPS.syncQuestionLocked(seenSignal)
		seenPS.convMu.Unlock()
		itemSeen, ok := seenPS.convProj.QuestionItem("q:seen")
		if !ok || itemSeen.Phase != wire.ConvPhaseLeft || itemSeen.TerminalOnly {
			t.Fatalf("seen panel left: %+v", itemSeen)
		}
		// A 未结时 B 的钩子编号交错到达：证明不能落到 A 上；反过来也不能落到 B 上。
		_, abPS, _ := newTallPanelRig(t, "A", qs)
		abPS.ask = nil
		feedTallPanel(t, abPS, []byte("? Which color?\r\n  Red\r\n  Green\r\n"))
		sigB := &convSignal{Kind: "question", AskTool: true, ToolUseID: "B", ask: newConvAsk("B", rawQuestions)}
		abPS.convMu.Lock()
		abPS.syncQuestionLocked(sigB)
		abPS.ask.goneSince = time.Now().Add(-convWaitGrace - time.Second)
		abPS.syncQuestionLocked(sigB)
		abPS.convMu.Unlock()
		itemA, ok := abPS.convProj.OpenQuestionItem()
		if !ok || itemA.MenuID != "q:A" || itemA.Phase != wire.ConvPhaseLeft || itemA.TerminalOnly {
			t.Fatalf("hook B attached to A: %+v", itemA)
		}
		_, bPS, _ := newTallPanelRig(t, "B", qs)
		bPS.ask = nil
		feedTallPanel(t, bPS, []byte("? Which color?\r\n  Red\r\n"))
		sigA := &convSignal{Kind: "question", AskTool: true, ToolUseID: "A", ask: newConvAsk("A", rawQuestions)}
		bPS.convMu.Lock()
		bPS.syncQuestionLocked(sigA)
		bPS.ask.goneSince = time.Now().Add(-convWaitGrace - time.Second)
		bPS.syncQuestionLocked(sigA)
		bPS.convMu.Unlock()
		itemB, ok := bPS.convProj.OpenQuestionItem()
		if !ok || itemB.MenuID != "q:B" || itemB.Phase != wire.ConvPhaseLeft || itemB.TerminalOnly {
			t.Fatalf("hook A attached to B: %+v", itemB)
		}
	})
}

func TestClaudeQuestionProofSurvivesSelfContinuedTurn(t *testing.T) {
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(t.TempDir(), "daemon.json"))
	hook := tallPanelBytes(t, "claude-hook-pretooluse-askuserquestion.json")
	var payload struct {
		ToolUseID string `json:"tool_use_id"`
		ToolInput struct {
			Questions []map[string]any `json:"questions"`
		} `json:"tool_input"`
	}
	if err := json.Unmarshal(hook, &payload); err != nil {
		t.Fatal(err)
	}
	sup, ps, _ := newTallPanelRig(t, payload.ToolUseID, payload.ToolInput.Questions)
	// The hook arrives before the transcript for the new question.
	ps.convProj = convproj.New(convproj.Options{SessionID: ps.sessionID, Vendor: convproj.VendorClaude, Version: "test", Epoch: "after-stop"})
	ps.ask = nil
	done := make(chan struct{}, 1)
	blocked := make(chan wire.SessionBlocked, 1)
	sup.emit = func(frame wire.Frame) {
		if frame.Type == wire.TypeTurnDone {
			select {
			case done <- struct{}{}:
			default:
			}
		}
		if frame.Type == wire.TypeSessionBlocked {
			var b wire.SessionBlocked
			if frame.Decode(&b) == nil && b.Blocked {
				select {
				case blocked <- b:
				default:
				}
			}
		}
	}
	sup.SetTurnGenerationCapture(func(string) string { return "same-generation" })
	sup.mu.Lock()
	sup.sessMeta[ps.sessionID] = sessionMeta{vendor: "claude-code"}
	sup.mu.Unlock()
	stop := tuiCompletionRecord{Outcome: "completed", EventID: "stop-1", StableID: true, Source: "vendor-hook"}
	if !sup.reportTUIOutcome(ps.sessionID, "claude-code", stop) {
		t.Fatal("first stop rejected")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("completion not emitted")
	}
	if sup.reportTUIOutcome(ps.sessionID, "claude-code", stop) {
		t.Fatal("duplicate stop accepted")
	}
	record, ok := normalizeVendorWaitOutcome("claude-code", "blocked", hook)
	if !ok || !sup.reportTUIOutcome(ps.sessionID, "claude-code", record) {
		t.Fatal("next question proof was dropped")
	}
	signal := ps.convSignal.Load()
	if signal == nil || signal.Kind != "question" || !signal.AskTool {
		t.Fatalf("missing proof: %+v", signal)
	}
	select {
	case event := <-blocked:
		if !event.Blocked {
			t.Fatalf("wrong event: %+v", event)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("blocked event not emitted")
	}
	questions, err := json.Marshal(payload.ToolInput.Questions)
	if err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"type":"assistant","uuid":"` + payload.ToolUseID + `","timestamp":"2026-11-06T13:00:00Z","message":{"content":[{"type":"tool_use","id":"` + payload.ToolUseID + `","name":"AskUserQuestion","input":{"questions":` + string(questions) + `}}]}}`)
	ps.convMu.Lock()
	ps.convProj.FeedBatchNoDefer([]convproj.Line{{Data: raw, Off: 0, End: int64(len(raw)) + 1}}, time.Now().UnixMilli())
	ps.syncQuestionLocked(signal)
	proven := ps.ask != nil && ps.ask.proven
	ps.convMu.Unlock()
	if !proven {
		t.Fatal("question proof did not reach card")
	}
}

func tallPanelBytes(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "conv_ask", name))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// tallPanelQuestions 读一份钩子题面（questions[]），供改字与复制成两题。
func tallPanelQuestions(t *testing.T, name string) []map[string]any {
	t.Helper()
	var qs []map[string]any
	if err := json.Unmarshal(tallPanelBytes(t, name), &qs); err != nil {
		t.Fatal(err)
	}
	return qs
}

// flipLastRune 把最后一个字换掉：钩子与屏只差这一个字也必须判「对不上」。
func flipLastRune(s string) string {
	r := []rune(s)
	if r[len(r)-1] == '□' {
		r[len(r)-1] = '■'
	} else {
		r[len(r)-1] = '□'
	}
	return string(r)
}

// newTallPanelRig 把一页钩子题面接进真实的终端模拟器：80×24、Claude、卡已证明，留一份写入录制。
func newTallPanelRig(t *testing.T, id string, qs []map[string]any) (*ProcSupervisor, *ptySession, *drivingBackend) {
	t.Helper()
	hook, err := json.Marshal(qs)
	if err != nil {
		t.Fatal(err)
	}
	sup := NewProcSupervisor(context.Background(), &Config{}, func(wire.Frame) {}, nil, zap.NewNop())
	be := &drivingBackend{first: make(chan struct{})}
	ps := newPTYSession(sup, "s-"+id, ttySpecFor("claude-code"), "", be, 80, 24)
	t.Cleanup(func() { closeFixtureEmulator(ps) })
	ps.convVendor = convproj.VendorClaude
	ps.convProj = convproj.New(convproj.Options{SessionID: ps.sessionID, Vendor: convproj.VendorClaude, Version: "test", Epoch: id})
	raw := []byte(`{"type":"assistant","uuid":"` + id + `","timestamp":"2026-11-06T13:00:00Z","message":{"content":[{"type":"tool_use","id":"` + id + `","name":"AskUserQuestion","input":{"questions":` + string(hook) + `}}]}}`)
	ps.convProj.FeedBatchNoDefer([]convproj.Line{{Data: raw, Off: 0, End: int64(len(raw)) + 1}}, time.Now().UnixMilli())
	item, ok := ps.convProj.QuestionItem("q:" + id)
	if !ok {
		t.Fatalf("钩子题面没收下：%s", id)
	}
	ps.ask = &askCard{menuID: item.MenuID, proven: true}
	sup.mu.Lock()
	sup.sessions[ps.sessionID] = ps
	sup.mu.Unlock()
	return sup, ps, be
}

// syncTallPanel 走卡状态的那一个入口（持 convMu），返回同步之后的卡。
func syncTallPanel(t *testing.T, ps *ptySession) wire.ConvItem {
	t.Helper()
	ps.convMu.Lock()
	ps.syncQuestionLocked(nil)
	ps.convMu.Unlock()
	item, ok := ps.convProj.OpenQuestionItem()
	if !ok {
		t.Fatal("提问卡不在开着的状态")
	}
	return item
}

func feedTallPanel(t *testing.T, ps *ptySession, raw []byte) {
	t.Helper()
	ps.emuMu.Lock()
	ps.modes.scan(raw)
	writeSanitized(ps.emu, &ps.emuSan, raw)
	ps.emuMu.Unlock()
}

// answerTallPanel 走产品作答入口（supervisor 那个同名方法只多一次派发与回执帧，不返回值）。
func answerTallPanel(ps *ptySession, request string, picks ...int) wire.ConvAnswerResult {
	return ps.AnswerConv(wire.ConvAnswer{SessionID: ps.sessionID, WaitID: ps.ask.menuID, RequestID: request, Answers: []wire.ConvAnswerPick{{Picks: picks}}})
}

// assertTallPanelRefused：钩子与屏对不上时作答必须停手（一个键都不按，回 native_changed），卡停在读题。
func assertTallPanelRefused(t *testing.T, ps *ptySession, be *drivingBackend, request string) {
	t.Helper()
	res := answerTallPanel(ps, request, 0)
	if res.Result != wire.ConvAnswerFailed || res.Reason != wire.ConvReasonNativeChanged {
		t.Fatalf("钩子与屏对不上时应回 native_changed：%+v", res)
	}
	if writes := tallPanelWrites(be); writes != "" {
		t.Fatalf("对不上的面板一个键都不该按：%q", writes)
	}
	if item := syncTallPanel(t, ps); item.Phase != wire.ConvPhaseLoading || questionCardInfo(item).Answerable {
		t.Fatalf("钩子与屏差一个字时卡应停在读题：%+v", item)
	}
}

func tallPanelWrites(be *drivingBackend) string {
	be.mu.Lock()
	defer be.mu.Unlock()
	var out []string
	for _, w := range be.writes {
		out = append(out, w.data)
	}
	return strings.Join(out, "|")
}
