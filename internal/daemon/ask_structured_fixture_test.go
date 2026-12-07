package daemon

import (
	"bufio"
	"context"
	"os"
	"testing"
)

// TestAskToShowFixtureStdio 不是普通用例：只在夹具环境变量下作为 MCP stdio 服务运行（供真机门用 re-exec 拉起）。
func TestAskToShowFixtureStdio(t *testing.T) {
	if os.Getenv(askFixtureEnv) != "1" {
		t.Skip("仅作为真机门的 stdio 夹具使用")
	}
	s := newMCPServer(&askFixtureDelegate{mockDelegate: &mockDelegate{}}, nil)
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 8<<20)
	out := bufio.NewWriter(os.Stdout)
	for in.Scan() {
		resp, respond := s.handleMessage(context.Background(), []byte(in.Text()))
		if !respond {
			continue
		}
		_, _ = out.Write(append(resp, '\n'))
		_ = out.Flush()
	}
	os.Exit(0)
}
