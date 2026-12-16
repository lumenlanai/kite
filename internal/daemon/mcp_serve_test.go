package daemon

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/daemon/daemontest/assertions"
	"github.com/lumenlanai/kite/kit/agenttext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// isolateMCPSocketDir 把 XDG_RUNTIME_DIR 指到本测试独占的 t.TempDir()。端点仍会在其下原子创建
// 0700 唯一子目录；若该路径在 macOS 上过长，则产品代码必须自行回退短基址，测试不特殊绕过。
func isolateMCPSocketDir(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
}

var mcpInstructionsText = assertions.MCPInstructionsText

// TestMCPInitializeFollowsSessionLocale 覆盖 DI-3。
func TestMCPInitializeFollowsSessionLocale(t *testing.T) {
	t.Setenv("KITE_DAEMON_EDITION", "solo")
	identity := func(locale string) wire.ActionToolResponse {
		raw, _ := json.Marshal(map[string]any{"role": "", "agentLocale": locale})
		return wire.ActionToolResponse{Status: wire.ActionToolStatusOK, Data: raw}
	}
	decl := agenttext.T(agenttext.EN, "instr.user_language", nil)
	// en：语言随起会话带下（SessionStart.AgentLocale），说明以英文声明开头，initialize 不问 relay；评审答复也是英文。
	enDelegate := &mockDelegate{actionResp: identity("zh")}
	en := newMCPServer(enDelegate, zap.NewNop())
	enIdent, _, _ := en.identities.issue("s_di_locale_en", false)
	enIdent.markAgentLocale("en")
	enCtx := withMCPIdentity(withMCPSessionID(context.Background(), "s_di_locale_en"), enIdent)
	if instr := mcpInstructionsText(t, en.initializeResult(enCtx)); !strings.HasPrefix(instr, decl+"\n\n") {
		t.Fatalf("en 对话的说明要以语言声明开头：%q", instr)
	}
	if enDelegate.actionCalls != 0 {
		t.Fatalf("initialize 不该问 relay，实际 %d 次", enDelegate.actionCalls)
	}
	got := reviewAnswerResult(agenttext.EN, wire.ReviewAnswer{ReqID: "cc_di_locale", Status: wire.ReviewStatusPending}, 2*time.Second)
	if len(got.Content) == 0 || !strings.HasPrefix(got.Content[0].Text, "The user has not answered yet") {
		t.Fatalf("en 对话的评审答复要是英文：%q", got.Content)
	}
	// zh / 查询失败：不输出声明，说明与改动前逐字相同。
	wantZh := mcpInstructionsFor("") + "\n\n" + sessiontools.ActionContractInstructions()
	for name, server := range map[string]*mcpServer{
		"zh":     newMCPServer(&mockDelegate{actionResp: identity("zh")}, zap.NewNop()),
		"failed": newMCPServer(&mockDelegate{actionErr: context.DeadlineExceeded}, zap.NewNop()),
	} {
		if instr := mcpInstructionsText(t, server.initializeResult(withMCPSessionID(context.Background(), "s_di_locale_"+name))); instr != wantZh {
			t.Fatalf("%s 要按 zh 出话、与改动前逐字相同：%q", name, instr)
		}
	}
}
