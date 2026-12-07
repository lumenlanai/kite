package daemon

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/redact"
	"github.com/lumenlanai/kite/wire"
)

type quotaCommandRunner func(*exec.Cmd) error

func probeAntigravityAgentQuota(ctx context.Context, spec AgentSpec, run quotaCommandRunner) quotaProbeResult {
	cmd := agentExecCmd(ctx, spec.Bin, []string{"usage"})
	cmd.Env = agentQuotaProcessEnvironment("antigravity")
	stdout := &limitedBuffer{limit: 16 << 10}
	stderr := &limitedBuffer{limit: 16 << 10}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if run == nil {
		run = (*exec.Cmd).Run
	}
	if err := run(cmd); err != nil {
		if ctx.Err() != nil {
			return quotaFailureForError(ctx, "probe_failed", err)
		}
		message := strings.ToLower(string(stdout.Bytes()) + "\n" + string(stderr.Bytes()))
		if strings.Contains(message, "log in") || strings.Contains(message, "login") {
			return quotaFailure(wire.AgentQuotaStatusNotLoggedIn, "not_logged_in", "Antigravity sign-in required")
		}
		return quotaFailure(wire.AgentQuotaStatusUnavailable, "probe_failed", "Antigravity usage could not be read")
	}
	if !stdout.over {
		if buckets := parseAntigravityUsage(string(stdout.Bytes())); len(buckets) != 0 {
			return quotaProbeResult{status: wire.AgentQuotaStatusOK, buckets: buckets}
		}
	}
	return quotaFailure(wire.AgentQuotaStatusUnavailable, "usage_parse_failed", "Antigravity returned an unrecognized usage report")
}

func parseAntigravityUsage(output string) []wire.AgentQuotaBucket {
	var buckets []wire.AgentQuotaBucket
	index := make(map[string]int)
	skipped := false
	for _, line := range strings.Split(strings.TrimRight(output, "\r\n"), "\n") {
		columns := strings.Split(strings.TrimSuffix(line, "\r"), "\t")
		if len(columns) != 4 || columns[0] == "" || redact.HasSecret([]byte(columns[0])) ||
			len(runtimeSafeCatalogValues(columns[:1])) == 0 {
			return nil
		}
		number, percent := strings.CutSuffix(columns[2], "%")
		remaining, err := strconv.Atoi(number)
		reset, timeErr := time.Parse(time.RFC3339, columns[3])
		if !percent || err != nil || remaining < 0 || remaining > 100 ||
			strings.ContainsAny(number, "+-") || timeErr != nil {
			return nil
		}
		window := wire.AgentQuotaWindow{UsedPercent: float64(100 - remaining)}
		switch columns[1] {
		case "Five Hour Limit Remaining":
			window.WindowDurationMins, window.Source = 300, "five_hour"
		case "Weekly Limit Remaining":
			window.WindowDurationMins, window.Source = 10080, "weekly"
		default:
			skipped = true
			continue
		}
		if remaining < 100 {
			window.ResetsAt = reset.Unix()
		}
		name := columns[0]
		i, exists := index[name]
		if !exists {
			i = len(buckets)
			index[name] = i
			buckets = append(buckets, wire.AgentQuotaBucket{
				ID: strings.Join(strings.Fields(strings.ToLower(name)), "-"), Name: name,
			})
		}
		buckets[i].Windows = append(buckets[i].Windows, window)
	}
	if skipped {
		zap.L().Debug("Antigravity usage included an unknown window")
	}
	return buckets
}
