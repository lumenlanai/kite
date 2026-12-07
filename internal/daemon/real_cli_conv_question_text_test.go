//go:build !windows

package daemon

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// 🔴 真机门（MENU-E）：真 Claude Code 在 64 列窄终端里把长题干按宽度折成多行、每行前画 `│`；对话里提问卡上的题干
// 必须没有竖线、被折断的行接回去，作者自己的换行 / 列表 / 代码块留着。KITE_PROBE_OUT 可把整屏写出来做夹具。
//
//	KITE_REAL_CLI_TEST=1 go test ./apps/kite-daemon/ -run TestRealCLIConvQuestionLongText -v
func TestRealCLIConvQuestionLongText(t *testing.T) {
	requireRealCLI(t)
	t.Setenv("KITE_REAL_COLS", "64")
	r := startRealDeliveryRig(t, "claude-code")
	const prompt = "Call the AskUserQuestion tool once with a single-select question: header \"范围\", multiSelect false, two options (labels \"放进本版\" and \"拆开分两次\", short descriptions). " +
		"The `question` argument MUST be this exact JSON string value, with every \\n being a real newline character and nothing added, removed or reflowed: " +
		"\"这次改动同时动了登录、搜索和通知三块，而且其中两块是上一版就遗留下来的老问题，现在要把它们放进同一个版本一起验，还是拆开分两次投产？\\nThe release candidate touches login, search and notifications at the same time, and two of those areas still carry regressions from the previous version.\\n\\n可选的做法如下：\\n- 放进本版，一次验完\\n- 拆开，分两次投产\\n1. 先修老问题\\n\\n```\\ngit log --oneline -3\\n```\\n> 引用的一句话\\n最后一行是一个很长的句子，用来确认在窄终端里它会被终端按宽度折成两行，而且折行的位置落在汉字中间。\". " +
		"After I answer, reply with exactly: DONE"
	if res := r.deliver("probe", prompt, 60*time.Second); res.Outcome != wire.DeliverWritten {
		t.Fatalf("提示词没写进去：%+v\n%s", res, r.screen())
	}
	var card *wire.ConvItem
	for end := time.Now().Add(150 * time.Second); time.Now().Before(end) && card == nil; {
		if card = waitingOf(r.ps.conversationSnapshot(wire.ConvSnapshotRequest{SessionID: r.sid}).Items); card == nil {
			time.Sleep(300 * time.Millisecond)
		}
	}
	if card == nil {
		t.Fatalf("对话里没有开出提问卡：\n%s", r.screen())
	}
	// 题面取自钩子负载，不从屏幕抄；等钩子把题面带来。
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end) && len(card.Questions) == 0; {
		time.Sleep(300 * time.Millisecond)
		if c := waitingOf(r.ps.conversationSnapshot(wire.ConvSnapshotRequest{SessionID: r.sid}).Items); c != nil {
			card = c
		}
	}
	if len(card.Questions) == 0 {
		t.Fatalf("提问卡上一直没有题面：%+v", card)
	}
	text := card.Questions[0].Text
	time.Sleep(1500 * time.Millisecond)
	screen := r.screen()
	if out := os.Getenv("KITE_PROBE_OUT"); out != "" {
		if err := os.WriteFile(out, []byte(screen), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if !strings.Contains(screen, "Enter to select") || card.State != wire.ConvWaitOpen {
		t.Fatalf("提问卡没有停在菜单上：\n%s", screen)
	}
	if strings.Contains(text, "│") {
		t.Fatalf("题干里还留着终端画的竖线：\n%s", text)
	}
	joined := false
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, "就遗留下来的老问题") && strings.HasSuffix(line, "分两次投产？") {
			joined = true
		}
	}
	if !joined {
		t.Fatalf("被终端折断的中文行没有接回去：\n%s\n--- 屏幕 ---\n%s", text, screen)
	}
	for _, want := range []string{"\n- 放进本版，一次验完\n- 拆开，分两次投产\n1. 先修老问题\n", "\n```\ngit log --oneline -3\n```\n"} {
		if !strings.Contains(text, want) {
			t.Fatalf("作者自己的列表 / 代码块被动了（缺 %q）：\n%s", want, text)
		}
	}
}
