package daemon

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/redact"
	"github.com/lumenlanai/kite/wire"
)

type antigravityQuotaProbeOptions struct {
	run func(*exec.Cmd) error
}

func probeAntigravityAgentQuota(ctx context.Context, spec AgentSpec, provided *antigravityQuotaProbeOptions) quotaProbeResult {
	dir, err := os.MkdirTemp("", "kite-quota-")
	if err != nil {
		return quotaFailure(wire.AgentQuotaStatusUnavailable, "probe_failed", "Antigravity usage could not be read")
	}
	defer func() { _ = os.RemoveAll(dir) }()
	cmd := agentExecCmd(ctx, spec.Bin, []string{"usage"})
	cmd.Dir = dir
	cmd.Env = agentQuotaProcessEnvironment("antigravity")
	stdout := &limitedBuffer{limit: 16 << 10}
	stderr := &limitedBuffer{limit: 16 << 10}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	run := (*exec.Cmd).Run
	if provided != nil && provided.run != nil {
		run = provided.run
	}
	if err := run(cmd); err != nil {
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
		if len(columns) != 4 {
			skipped = true
			continue
		}
		number, percent := strings.CutSuffix(columns[2], "%")
		remaining, err := strconv.Atoi(number)
		if !percent || err != nil || remaining < 0 || remaining > 100 ||
			strings.ContainsAny(number, "+-") {
			skipped = true
			continue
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
		if columns[3] != "" {
			reset, err := time.Parse(time.RFC3339, columns[3])
			if err != nil {
				skipped = true
				continue
			}
			if remaining < 100 {
				window.ResetsAt = reset.Unix()
			}
		}
		name := safeQuotaLabel(columns[0])
		if name == "" || redact.HasSecret([]byte(columns[0])) || len(runtimeSafeCatalogValues(columns[:1])) == 0 {
			continue
		}
		i, exists := index[name]
		if !exists {
			if len(buckets) == 8 {
				continue
			}
			i = len(buckets)
			index[name] = i
			buckets = append(buckets, wire.AgentQuotaBucket{
				ID: strings.Join(strings.Fields(strings.ToLower(name)), "-"), Name: name,
			})
		}
		buckets[i].Windows = append(buckets[i].Windows, window)
	}
	if skipped {
		zap.L().Debug("Antigravity usage included unrecognized rows")
	}
	return buckets
}
