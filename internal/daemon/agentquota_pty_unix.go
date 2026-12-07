//go:build !windows

package daemon

import (
	"context"

	"github.com/creack/pty"
)

func startAgentQuotaPTY(ctx context.Context, invocation quotaPTYInvocation) (ptyBackend, error) {
	cmd := agentExecCmd(ctx, invocation.bin, invocation.args)
	cmd.Dir = invocation.dir
	cmd.Env = append([]string(nil), invocation.env...)
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: quotaPTYCols, Rows: quotaPTYRows})
	if err != nil {
		return nil, err
	}
	return newUnixPTYBackend(ptmx, cmd), nil
}
