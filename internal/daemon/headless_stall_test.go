//go:build !windows

package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// 结构化输出收不了尾：codex 只打开场两行事件，然后一行都不再输出（实拍形态见 headless_stall.go）。
// 窗口取 1.5 秒：要盖住起一个脚本进程的开销（macOS CI 上约 0.5 秒），否则重跑那次还没执行第一行就被判卡住。
const stallWindow = 1500 * time.Millisecond
const stallSchema = `{"type":"object","required":["a"],"additionalProperties":false,"properties":{"a":{"type":"string"}}}`

func stallLink(t *testing.T, script string, window time.Duration) (*RelayLink, string) {
	t.Helper()
	ws := t.TempDir()
	fake := filepath.Join(ws, "fakecodex.sh")
	count := filepath.Join(ws, "count")
	const version = "if [ \"$1\" = --version ]; then echo 'codex-cli 0.170.0'; exit 0; fi\n"
	body := "#!/bin/sh\n" + version + "cat >/dev/null\n" + strings.TrimPrefix(script, "#!/bin/sh\n")
	if err := os.WriteFile(fake, []byte(strings.ReplaceAll(body, "COUNT", count)), 0o755); err != nil {
		t.Fatal(err)
	}
	link := newRemoteTestLink(&Config{Workspace: ws, MachineID: "m-target", AgentBins: map[string]AgentSpec{"codex": {Bin: fake}}})
	link.headlessStallWindowForTest = window
	return link, count
}

func runs(t *testing.T, count string) int {
	t.Helper()
	b, _ := os.ReadFile(count)
	return strings.Count(string(b), "x")
}

const opening = `echo '{"type":"thread.started","thread_id":"t"}'; echo '{"type":"turn.started"}'; `
const answer = `echo '{"type":"item.completed","item":{"type":"agent_message","text":"{\"a\":\"ok\"}"}}'; echo '{"type":"turn.completed"}'`

func TestStructuredResultThatNeverFinishesIsRetriedOnce(t *testing.T) {
	// 第一次卡在收尾，第二次正常出结果。
	link, count := stallLink(t, "#!/bin/sh\necho x >> COUNT\n"+opening+"\nif [ $(wc -l < COUNT) -eq 1 ]; then sleep 10; fi\n"+answer+"\n", stallWindow)
	start := time.Now()
	resp := link.runRemoteAgent(wire.RemoteAgentRequest{ReqID: "r-stall", Agent: "codex", Prompt: "plan", OutputSchema: stallSchema, MaxRuntimeSeconds: 60})
	if resp.Status != wire.RemoteStatusOK || !strings.Contains(resp.Result, `"ok"`) {
		t.Fatalf("卡住的那次应被收掉并重跑出结果：%+v", resp)
	}
	if n := runs(t, count); n != 2 {
		t.Fatalf("应恰好跑两次，got %d", n)
	}
	if took := time.Since(start); took > 8*time.Second {
		t.Fatalf("应在静默窗口到点就收掉，不等卡住的进程自己结束：%s", took)
	}
}

func TestStructuredResultStallAfterWorkIsNotRerun(t *testing.T) {
	// 已经跑过一条命令再卡住：不能原样重跑（会把做过的事再做一遍），如实报失败。
	link, count := stallLink(t, "#!/bin/sh\necho x >> COUNT\n"+opening+`echo '{"type":"item.started","item":{"type":"command_execution","command":"ls"}}'`+"\nsleep 10\n", stallWindow)
	resp := link.runRemoteAgent(wire.RemoteAgentRequest{ReqID: "r-stall-work", Agent: "codex", Prompt: "plan", OutputSchema: stallSchema, MaxRuntimeSeconds: 60})
	if resp.Status != wire.RemoteStatusError || resp.ErrorCode != wire.RemoteAgentErrorTimeout || !strings.Contains(resp.Error, "no progress") {
		t.Fatalf("应如实报没有进展：%+v", resp)
	}
	if n := runs(t, count); n != 1 {
		t.Fatalf("动过手的不能重跑，got %d 次", n)
	}
}

func TestStructuredResultStallingTwiceFails(t *testing.T) {
	link, count := stallLink(t, "#!/bin/sh\necho x >> COUNT\n"+opening+"\nsleep 10\n", stallWindow)
	resp := link.runRemoteAgent(wire.RemoteAgentRequest{ReqID: "r-stall-twice", Agent: "codex", Prompt: "plan", OutputSchema: stallSchema, MaxRuntimeSeconds: 60})
	if resp.Status != wire.RemoteStatusError || resp.ErrorCode != wire.RemoteAgentErrorTimeout {
		t.Fatalf("重跑仍卡住应报失败：%+v", resp)
	}
	if n := runs(t, count); n != 2 {
		t.Fatalf("最多重跑一次，got %d 次", n)
	}
}

func TestSlowPlainCallIsNotCutByStallWatch(t *testing.T) {
	// 不要求结构化输出的调用不看静默：慢慢想完照样拿到结果。
	link, count := stallLink(t, "#!/bin/sh\necho x >> COUNT\n"+opening+"\nsleep 3\n"+answer+"\n", stallWindow)
	resp := link.runRemoteAgent(wire.RemoteAgentRequest{ReqID: "r-plain", Agent: "codex", Prompt: "plan", MaxRuntimeSeconds: 60})
	if resp.Status != wire.RemoteStatusOK {
		t.Fatalf("非结构化调用不该被静默看门狗收掉：%+v", resp)
	}
	if n := runs(t, count); n != 1 {
		t.Fatalf("got %d 次", n)
	}
}
