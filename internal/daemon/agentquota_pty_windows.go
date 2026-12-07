//go:build windows

package daemon

import (
	"context"
	"fmt"

	"go.uber.org/zap"
)

func startAgentQuotaPTY(ctx context.Context, invocation quotaPTYInvocation) (ptyBackend, error) {
	if !conPTYAvailable() {
		return nil, fmt.Errorf("ConPTY unavailable")
	}
	supervisor := &ProcSupervisor{ctx: ctx, log: zap.NewNop()}
	return startConPTYWithEnvironment(supervisor, invocation.bin, invocation.args, invocation.dir, invocation.env, quotaPTYCols, quotaPTYRows)
}
