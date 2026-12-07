package daemon

import (
	"context"
	"io"
	"os"
	"os/exec"
	"runtime"
	"time"
)

// The direct shell parent's lifetime and output drain are separate clocks. Supplying OS files
// makes Cmd.Wait reap only that parent, even if descendants retain stdout/stderr handles.
// Closing our readers after the drain budget cannot kill or manage detached descendants.
// Agent streaming/spared-server behavior still uses runCappedProcessSparing unchanged.
func runCappedShellProcess(ctx context.Context, cmd *exec.Cmd, timeout time.Duration) cappedProcResult {
	if ctx.Err() != nil {
		return cappedProcResult{exitCode: -1, cancelled: true}
	}
	out := &capWriter{limit: maxRemoteOutputBytes}
	stderr := &capWriter{limit: maxRemoteOutputBytes}
	outR, outW, err := os.Pipe()
	if err != nil {
		return cappedProcResult{exitCode: -1, startErr: err}
	}
	defer outR.Close()
	defer outW.Close()
	errR, errW, err := os.Pipe()
	if err != nil {
		return cappedProcResult{exitCode: -1, startErr: err}
	}
	defer errR.Close()
	defer errW.Close()
	cmd.Stdout, cmd.Stderr = outW, errW
	setProcGroup(cmd)
	if err := cmd.Start(); err != nil {
		return cappedProcResult{exitCode: -1, startErr: err}
	}
	_ = outW.Close()
	_ = errW.Close()
	drained := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(out, outR); drained <- struct{}{} }()
	go func() { _, _ = io.Copy(stderr, errR); drained <- struct{}{} }()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	result := waitRemoteShellParent(ctx, done, timeout, func() { termProcGroup(cmd) }, func() { killProcGroup(cmd) })

	drainTimer := time.NewTimer(remoteReapHardSlack)
	defer drainTimer.Stop()
	for streams := 0; streams < 2; streams++ {
		select {
		case <-drained:
		case <-drainTimer.C:
			result.outputIncomplete = true
			_ = outR.Close()
			_ = errR.Close()
			// Closing readers releases only our bounded copy goroutines.
			for ; streams < 2; streams++ {
				<-drained
			}
		}
	}
	result.stdout, result.stderr = out.String(), stderr.String()
	return result
}

// waitRemoteShellParent owns the execution and process-reaping clocks. Keeping the
// OS wait channel separate lets tests verify exact deadlines without host scheduling.
func waitRemoteShellParent(ctx context.Context, done <-chan error, timeout time.Duration, term, kill func()) cappedProcResult {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	result := cappedProcResult{exitCode: -1}
	var waitErr error
	parentDone := false
	select {
	case waitErr = <-done:
		parentDone = true
	case <-ctx.Done():
		result.cancelled = true
	case <-timer.C:
		select {
		case waitErr = <-done:
			parentDone = true
		default:
			result.timedOut = true
		}
	}
	if !parentDone {
		term()
		grace := time.NewTimer(remoteProcKillGrace)
		select {
		case waitErr = <-done:
			parentDone = true
			grace.Stop()
			if runtime.GOOS != "windows" {
				kill() // Reap the remaining owned Unix group; Windows cannot reliably address a tree after parent exit.
			}
		case <-grace.C:
			kill()
			select {
			case waitErr = <-done:
				parentDone = true
			case <-time.After(remoteReapHardSlack):
			}
		}
	}
	if parentDone {
		result.exitCode = exitCodeOf(waitErr)
	}
	return result
}
