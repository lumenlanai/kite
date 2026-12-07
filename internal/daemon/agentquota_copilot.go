package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lumenlanai/kite/wire"
)

const (
	copilotQuotaMaxFrameBytes   = 1 << 20
	copilotQuotaMaxHeaderBytes  = 32 << 10
	copilotQuotaProtocolVersion = 3
)

// copilotQuotaProcessTransport speaks the framing used by the official Copilot SDK:
// JSON-RPC bodies are wrapped in LSP-style Content-Length frames. Stdout is protocol-only;
// stderr is discarded so authentication/backend text can never enter daemon logs or responses.
type copilotQuotaProcessTransport struct {
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	lines    chan []byte
	done     chan struct{}
	waited   chan struct{}
	writeMu  sync.Mutex
	closeOne sync.Once
}

func openCopilotQuotaTransport(ctx context.Context, bin string, args []string) (quotaTransport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// CommandContext 在 deadline 到达时只会杀顶层进程；Windows npm .cmd
	// wrapper 或子 server 可因此脱离，等 defer Close 再 taskkill /T 时父 PID 已不在。
	// 探针的 ctx 仍由 waitQuotaRPC 监督，子进程故意不交给 CommandContext
	// 单进程 kill；所有退出路径都 defer Close，由它同步收割整组/整树。
	cmd := agentExecCmd(context.Background(), bin, args)
	cmd.Env = agentQuotaProcessEnvironment("copilot")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	cmd.Stderr = io.Discard
	// Copilot may be a Windows npm .cmd shim. Put every probe in its own process group so
	// Close can reap the wrapper and descendants rather than leaking one server per poll.
	setProcGroup(cmd)
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, err
	}

	t := &copilotQuotaProcessTransport{
		cmd:    cmd,
		stdin:  stdin,
		lines:  make(chan []byte, 16),
		done:   make(chan struct{}),
		waited: make(chan struct{}),
	}
	go t.readLoop(stdout)
	return t, nil
}

func (t *copilotQuotaProcessTransport) readLoop(stdout io.Reader) {
	defer close(t.lines)
	reader := bufio.NewReaderSize(stdout, 32<<10)
	for {
		body, err := readCopilotQuotaFrame(reader)
		if err != nil {
			return
		}
		select {
		case t.lines <- body:
		case <-t.done:
			return
		}
	}
}

func readCopilotQuotaFrame(reader *bufio.Reader) ([]byte, error) {
	contentLength := -1
	headerBytes := 0
	for {
		lineBytes, err := reader.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			return nil, errors.New("copilot quota frame headers too large")
		}
		if err != nil {
			return nil, err
		}
		headerBytes += len(lineBytes)
		if headerBytes > copilotQuotaMaxHeaderBytes {
			return nil, errors.New("copilot quota frame headers too large")
		}
		line := string(lineBytes)
		line = strings.TrimSuffix(line, "\n")
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			break
		}
		name, value, ok := strings.Cut(line, ":")
		if !ok || !strings.EqualFold(strings.TrimSpace(name), "content-length") {
			continue
		}
		if contentLength >= 0 {
			return nil, errors.New("duplicate copilot quota content length")
		}
		length, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || length <= 0 || length > copilotQuotaMaxFrameBytes {
			return nil, errors.New("invalid copilot quota content length")
		}
		contentLength = length
	}
	if contentLength < 0 {
		return nil, errors.New("copilot quota frame missing content length")
	}
	body := make([]byte, contentLength)
	if _, err := io.ReadFull(reader, body); err != nil {
		return nil, err
	}
	return body, nil
}

func writeCopilotQuotaFrame(writer io.Writer, body []byte) error {
	if len(body) == 0 || len(body) > copilotQuotaMaxFrameBytes {
		return errors.New("invalid copilot quota frame body")
	}
	header := []byte("Content-Length: " + strconv.Itoa(len(body)) + "\r\n\r\n")
	if err := writeCopilotAll(writer, header); err != nil {
		return err
	}
	return writeCopilotAll(writer, body)
}

func writeCopilotAll(writer io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := writer.Write(data)
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}

func (t *copilotQuotaProcessTransport) Send(body []byte) error {
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	return writeCopilotQuotaFrame(t.stdin, body)
}

func (t *copilotQuotaProcessTransport) Lines() <-chan []byte { return t.lines }

func (t *copilotQuotaProcessTransport) Close() error {
	t.closeOne.Do(func() {
		close(t.done)
		// Wait 不在后台提前 reap：只要这里尚未收割，pid/pgid 就不会被
		// OS 复用。先杀整组/树，再杀顶层和关 stdin，避免先关管道让 wrapper
		// 退出后丢失对子 server 的 taskkill /T 根。
		killProcGroup(t.cmd)
		if t.cmd.Process != nil {
			_ = t.cmd.Process.Kill() // tree-kill failure fallback for the top-level wrapper
		}
		_ = t.stdin.Close()
		go func() {
			_ = t.cmd.Wait()
			close(t.waited)
		}()
		// cmd.Wait runs exactly once in the reaper goroutine. Never let a broken launcher
		// block quota service shutdown; the goroutine still reaps if the OS reports exit late.
		select {
		case <-t.waited:
		case <-time.After(2 * time.Second):
		}
	})
	return nil
}

type copilotConnectResult struct {
	OK              bool   `json:"ok"`
	ProtocolVersion int64  `json:"protocolVersion"`
	Version         string `json:"version"`
}

type copilotAccountQuotaSnapshot struct {
	IsUnlimitedEntitlement           *bool    `json:"isUnlimitedEntitlement"`
	EntitlementRequests              *int64   `json:"entitlementRequests"`
	UsedRequests                     *int64   `json:"usedRequests"`
	UsageAllowedWithExhaustedQuota   *bool    `json:"usageAllowedWithExhaustedQuota"`
	RemainingPercentage              *float64 `json:"remainingPercentage"`
	Overage                          *float64 `json:"overage"`
	OverageAllowedWithExhaustedQuota *bool    `json:"overageAllowedWithExhaustedQuota"`
	ResetDate                        *string  `json:"resetDate"`
	// hasQuota is present in current runtimes although the experimental public
	// schema does not yet declare it. It disambiguates inapplicable zero buckets.
	HasQuota *bool `json:"hasQuota"`
}

type copilotAccountQuotaResult struct {
	AccountEmail   string                                 `json:"accountEmail"`
	QuotaSnapshots map[string]copilotAccountQuotaSnapshot `json:"quotaSnapshots"`
}

// probeCopilotAgentQuota follows the public SDK server contract without creating a session:
// connect performs the transport handshake, then account.getQuota reads the current logged-in
// account. ExtraArgs are intentionally ignored because they belong to the user's agent session.
// We retain the user's real HOME/keyring paths and Copilot-specific authentication through a strict
// environment allowlist: replacing COPILOT_HOME or adding --no-auto-login would query a different/no
// account, while inheriting the daemon's entire environment would expose unrelated secrets. The
// strict RPC whitelist below gives the server no session/model/plugin/hook/MCP/tool/prompt request;
// auto-update is disabled and stderr dropped.
func probeCopilotAgentQuota(ctx context.Context, spec AgentSpec, open quotaTransportFactory) quotaProbeResult {
	if open == nil {
		open = openCopilotQuotaTransport
	}
	args := []string{"--headless", "--no-auto-update", "--log-level", "none", "--stdio"}
	transport, err := open(ctx, spec.Bin, args)
	if err != nil {
		var execErr *exec.Error
		if errors.As(err, &execErr) || errors.Is(err, exec.ErrNotFound) {
			return quotaFailure(wire.AgentQuotaStatusUnavailable, "cli_not_found", "本机未找到 Copilot CLI")
		}
		return quotaFailure(wire.AgentQuotaStatusUnavailable, "probe_start_failed", "无法启动 Copilot 额度探针")
	}
	defer func() { _ = transport.Close() }()

	if err := sendQuotaRPC(transport, 1, "connect", map[string]any{}); err != nil {
		return quotaFailureForCopilotError(ctx, "probe_write_failed", err)
	}
	connectResponse, err := waitQuotaRPC(ctx, transport.Lines(), 1)
	if err != nil {
		return quotaFailureForCopilotError(ctx, "probe_connect_failed", err)
	}
	if connectResponse.Error != nil {
		return quotaFailureForCopilotRPC(connectResponse.Error)
	}
	var connected copilotConnectResult
	if len(connectResponse.Result) == 0 || json.Unmarshal(connectResponse.Result, &connected) != nil ||
		!connected.OK || strings.TrimSpace(connected.Version) == "" {
		return quotaFailure(wire.AgentQuotaStatusUnavailable, "malformed_response", "Copilot 返回了无法识别的握手数据")
	}
	if connected.ProtocolVersion != copilotQuotaProtocolVersion {
		return quotaFailure(wire.AgentQuotaStatusUnsupported, "protocol_not_supported", "当前 Copilot CLI 的结构化额度协议版本不受支持")
	}

	if err := sendQuotaRPC(transport, 2, "account.getQuota", map[string]any{}); err != nil {
		return quotaFailureForCopilotError(ctx, "probe_write_failed", err)
	}
	response, err := waitQuotaRPC(ctx, transport.Lines(), 2)
	if err != nil {
		return quotaFailureForCopilotError(ctx, "probe_read_failed", err)
	}
	if response.Error != nil {
		return quotaFailureForCopilotRPC(response.Error)
	}
	var result copilotAccountQuotaResult
	if len(response.Result) == 0 || json.Unmarshal(response.Result, &result) != nil {
		return quotaFailure(wire.AgentQuotaStatusUnavailable, "malformed_response", "Copilot 返回了无法识别的额度数据")
	}
	buckets := normalizeCopilotQuota(result)
	if len(buckets) == 0 {
		return quotaFailure(wire.AgentQuotaStatusUnavailable, "quota_not_returned", "当前 Copilot 账户未返回可核实的额度数据")
	}
	return quotaProbeResult{
		status: wire.AgentQuotaStatusOK, buckets: buckets,
		accountFingerprint: agentAccountFingerprint("copilot", result.AccountEmail),
		accountLabel:       maskedAgentAccountLabel(result.AccountEmail),
	}
}

func quotaFailureForCopilotError(ctx context.Context, fallbackCode string, err error) quotaProbeResult {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return quotaFailure(wire.AgentQuotaStatusTimeout, "probe_timeout", "读取 Copilot 额度超时")
	}
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return quotaFailure(wire.AgentQuotaStatusUnavailable, "probe_canceled", "Copilot 额度读取已取消")
	}
	return quotaFailure(wire.AgentQuotaStatusUnavailable, fallbackCode, "暂时无法读取 Copilot 额度")
}

func quotaFailureForCopilotRPC(rpcErr *quotaRPCError) quotaProbeResult {
	if rpcErr == nil {
		return quotaFailure(wire.AgentQuotaStatusUnavailable, "provider_unavailable", "Copilot 额度服务暂不可用")
	}
	message := strings.ToLower(rpcErr.Message)
	if rpcErr.Code == -32601 || strings.Contains(message, "method not found") || strings.Contains(message, "unhandled method") {
		return quotaFailure(wire.AgentQuotaStatusUnsupported, "method_not_supported", "当前 Copilot CLI 版本不支持结构化账户额度读取")
	}
	for _, marker := range []string{"not authenticated", "not logged in", "unauthorized", "authentication required", "login required"} {
		if strings.Contains(message, marker) {
			return quotaFailure(wire.AgentQuotaStatusNotLoggedIn, "not_logged_in", "Copilot 尚未登录，无法读取账户额度")
		}
	}
	return quotaFailure(wire.AgentQuotaStatusUnavailable, "provider_unavailable", "Copilot 额度服务暂不可用")
}

func normalizeCopilotQuota(result copilotAccountQuotaResult) []wire.AgentQuotaBucket {
	keys := make([]string, 0, len(result.QuotaSnapshots))
	for key := range result.QuotaSnapshots {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	buckets := make([]wire.AgentQuotaBucket, 0, len(keys))
	for _, key := range keys {
		snapshot := result.QuotaSnapshots[key]
		if snapshot.IsUnlimitedEntitlement == nil || snapshot.EntitlementRequests == nil ||
			snapshot.UsedRequests == nil || snapshot.UsageAllowedWithExhaustedQuota == nil ||
			snapshot.RemainingPercentage == nil || snapshot.Overage == nil ||
			snapshot.OverageAllowedWithExhaustedQuota == nil {
			continue
		}
		remaining := *snapshot.RemainingPercentage
		unlimited := *snapshot.IsUnlimitedEntitlement
		if math.IsNaN(remaining) || math.IsInf(remaining, 0) || *snapshot.EntitlementRequests < -1 ||
			*snapshot.UsedRequests < 0 || *snapshot.Overage < 0 || (!unlimited && (remaining < 0 || remaining > 100)) {
			continue
		}
		// Current token-based accounts may return a schema-shaped category that is not
		// applicable to the plan: no entitlement, no use, no overage, hasQuota=false.
		// Rendering 100% used for that placeholder would be a fabricated exhausted quota.
		if !unlimited && *snapshot.EntitlementRequests == 0 && *snapshot.UsedRequests == 0 && *snapshot.Overage == 0 {
			continue
		}
		window := wire.AgentQuotaWindow{
			Source:      "billing_period",
			UsedPercent: 100 - remaining,
			Unlimited:   unlimited,
		}
		if window.Unlimited {
			window.UsedPercent = 0 // ignored by consumers when Unlimited=true
		}
		// Copilot 1.0.69/1.0.70 currently returns resetDate≈query time rather than a
		// verified billing reset. Keep resetsAt absent until the structured contract
		// gives it stable reset semantics.
		bucketID := safeQuotaLabel(key)
		if bucketID == "" {
			continue
		}
		buckets = append(buckets, wire.AgentQuotaBucket{
			ID:      bucketID,
			Name:    copilotQuotaDisplayName(key),
			Windows: []wire.AgentQuotaWindow{window},
		})
	}
	return buckets
}

func copilotQuotaDisplayName(key string) string {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "chat":
		return "Chat"
	case "completions":
		return "Completions"
	case "premium_interactions":
		return "Premium requests"
	default:
		return safeQuotaLabel(key)
	}
}

func probeCopilotAgentAccount(ctx context.Context, spec AgentSpec) agentAccountResult {
	var result agentAccountResult
	quota := probeCopilotAgentQuota(ctx, spec, openCopilotQuotaTransport)
	switch quota.status {
	case wire.AgentQuotaStatusOK:
		result = agentAccountResult{status: wire.AgentAccountStatusDetected,
			accountFingerprint: quota.accountFingerprint, accountLabel: quota.accountLabel}
		if result.accountFingerprint != "" {
			result.scopeConfidence = "verified"
		} else {
			result.scopeConfidence = "machine"
		}
	case wire.AgentQuotaStatusNotLoggedIn:
		result = accountFailure(wire.AgentAccountStatusNotLoggedIn, quota.errorCode, quota.message)
	case wire.AgentQuotaStatusUnsupported:
		result = accountFailure(wire.AgentAccountStatusUnsupported, quota.errorCode, quota.message)
	default:
		result = accountFailure(wire.AgentAccountStatusUnavailable, quota.errorCode, quota.message)
	}
	return result
}
