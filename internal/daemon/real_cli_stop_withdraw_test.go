//go:build !windows

package daemon

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// 🔴 真机门：停止时全停、撤回保留（用户 2026-11-04 定）。
// Claude 忙时终端里排着一句，按停止：这一轮停下，排着的那句撤回输入框、不被提交，也不被丢掉。
// 修前（只按 Esc）：Claude 中断后立刻把排着的那句交出去，智能体接着干下一件。
//
//	KITE_REAL_CLI_TEST=1 go test ./apps/kite-daemon/ -run TestRealCLIStopWithdrawsClaudeQueue -v
func TestRealCLIStopWithdrawsClaudeQueue(t *testing.T) {
	requireRealCLI(t)
	r := startRealDeliveryRig(t, "claude-code")
	ev := &realEvidence{}
	defer ev.flush(t, "stop-withdraw-claude")

	first := r.deliver("sw-1", "不要调用任何工具，直接写一篇约 1500 字的文章讲茶的历史，最后单独一行写 FIRST-DONE。", 60*time.Second)
	if first.Outcome != wire.DeliverWritten && first.Outcome != wire.DeliverDelivered {
		t.Fatalf("第一句没送进去：%+v\n%s", first, r.screen())
	}
	time.Sleep(8 * time.Second) // 让它真的在写

	mark := fmt.Sprintf("WITHDRAW%d", time.Now().UnixNano()%1_000_000)
	second := r.deliver("sw-2", "只回复一个词："+mark, 60*time.Second)
	ev.put("second", second)
	// 「排进 Claude 自己的排队」以原生记录为准（下面读 queue-operation 计数）：送达回执先回 written，
	// native_queued 是之后配对到 enqueue 才补发的，这里不拿第一次回执判。
	if second.Outcome != wire.DeliverWritten {
		t.Fatalf("第二句应写进终端（智能体忙，排队而不是立刻成为一轮）：%+v\n%s", second, r.screen())
	}
	deadline := time.Now().Add(10 * time.Second)
	for r.ps.convProj.NativeQueued() == 0 && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if n := r.ps.convProj.NativeQueued(); n == 0 {
		t.Fatalf("记录里没读到排着的那句\n%s", r.transcriptTail(3000))
	}

	if err := r.ps.Stop(); err != nil {
		t.Fatalf("停止失败：%v", err)
	}
	time.Sleep(20 * time.Second) // 修前在这段时间里那句会被提交、模型回出标记

	ev.put("screen", r.screen())
	if n := r.ps.convProj.NativeQueued(); n != 0 {
		t.Errorf("停止后排队里还剩 %d 句", n)
	}
	path, _ := r.ps.convSrcPath.Load().(string)
	submitted, withdrawn := scanStopWithdraw(t, path, mark)
	ev.put("submitted", submitted)
	ev.put("withdrawn", withdrawn)
	if submitted {
		t.Fatalf("排着的那句在停止后被提交了（智能体接着干了下一件）\n%s", r.transcriptTail(4000))
	}
	if !withdrawn {
		t.Fatalf("记录里没有撤回（popAll）那句\n%s", r.transcriptTail(4000))
	}
	if box, ok := r.box(); !ok || !strings.Contains(strings.ReplaceAll(box, " ", ""), mark) {
		t.Fatalf("撤回的那句应留在输入框里：box=%q ok=%v\n%s", box, ok, r.screen())
	}
}

// scanStopWithdraw 读原生记录：标记有没有作为用户消息提交（type=user），有没有被 popAll 撤回。
func scanStopWithdraw(t *testing.T, path, mark string) (submitted, withdrawn bool) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("读记录：%v", err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		line := sc.Text()
		if !strings.Contains(line, mark) {
			continue
		}
		var rec struct {
			Type      string `json:"type"`
			Operation string `json:"operation"`
		}
		if json.Unmarshal([]byte(line), &rec) != nil {
			continue
		}
		switch {
		case rec.Type == "user" || rec.Type == "assistant":
			submitted = true
		case rec.Type == "queue-operation" && rec.Operation == "popAll":
			withdrawn = true
		}
	}
	return submitted, withdrawn
}
