package daemon

import (
	"context"
	"encoding/json"
	"flag"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// statusline_tap.go —— 主对话的上下文用量。
//
// claude 的会话记录里只有每一轮用了多少 token，没有窗口有多大；窗口大小与它自己算的占用比例只出现在
// 它交给状态栏命令的那份输入里（context_window.context_window_size / total_input_tokens）。于是 kite 起
// claude 时在那一份 --settings 里挂一个状态栏命令：就是 daemon 自己的 `statusline-tap`，把这两个数写进
// 本会话的私有目录（0700 / 0600，随会话清理），由完成事件轮询器顺手读走、上报 relay。
//
// 🔴 不能抢用户自己的状态栏：--settings 会盖过用户在 settings.json 里配的 statusLine。所以 tap 读完之后
// 按 claude 的先后（项目 local → 项目 → 用户）找到用户自己的那条命令，把同一份输入原样交给它，它打印什么
// 我们就打印什么；用户没配就什么也不打印（与没有状态栏时一样）。Windows 上不挂（那边的命令解释器不同，
// 没核实过就不碰），那里的 claude 会话如实没有用量。
//
// codex 不需要这一步：它的会话记录里每一轮都有 token_count（last_token_usage + model_context_window）。

const statuslineTapMaxInput = 1 << 20

func runStatuslineTap(args []string) int {
	fs := flag.NewFlagSet("statusline-tap", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	out := fs.String("out", "", "本会话的上下文用量文件")
	if err := fs.Parse(args); err != nil || *out == "" {
		return 0
	}
	payload, _ := io.ReadAll(io.LimitReader(os.Stdin, statuslineTapMaxInput))
	var in struct {
		Version string `json:"version"`
		Model   struct {
			ID string `json:"id"`
		} `json:"model"`
		Effort struct {
			Level string `json:"level"`
		} `json:"effort"`
		SessionID string `json:"session_id"`
		Cost      struct {
			USD *float64 `json:"total_cost_usd"`
		} `json:"cost"`
		Cwd           string `json:"cwd"`
		ContextWindow *struct {
			Size  int64 `json:"context_window_size"`
			Input int64 `json:"total_input_tokens"`
		} `json:"context_window"`
		Workspace struct {
			CurrentDir string `json:"current_dir"`
			ProjectDir string `json:"project_dir"`
		} `json:"workspace"`
	}
	if json.Unmarshal(payload, &in) == nil {
		v := contextUsageFile{At: time.Now().UTC(), NativeSessionID: in.SessionID, EstimatedUSD: in.Cost.USD, Version: convClip(in.Version, 128)}
		if in.ContextWindow != nil && in.ContextWindow.Size > 0 && in.ContextWindow.Input >= 0 {
			v.Used, v.Window = in.ContextWindow.Input, in.ContextWindow.Size
		}
		if wire.ConcreteModelValue(in.Model.ID) {
			v.Model = in.Model.ID
		}
		if wire.ConcreteEffortValue(in.Effort.Level) {
			v.Effort = in.Effort.Level
		}
		if v.Version != "" || v.Window > 0 || v.Model != "" || v.Effort != "" || v.EstimatedUSD != nil {
			writeStatuslineUsageFile(*out, v)
		}
	}
	dir := in.Workspace.ProjectDir
	if dir == "" {
		dir = in.Workspace.CurrentDir
	}
	if dir == "" {
		dir = in.Cwd
	}
	if command := userClaudeStatusLine(dir); command != "" && runtime.GOOS != "windows" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cmd := newSysCmd(ctx, "sh", "-c", command)
		cmd.Stdin = strings.NewReader(string(payload))
		cmd.Stdout = os.Stdout
		cmd.Dir = dir
		_ = cmd.Run()
	}
	return 0
}

type contextUsageFile struct {
	Version         string    `json:"version,omitempty"`
	NativeSessionID string    `json:"nativeSessionId,omitempty"`
	EstimatedUSD    *float64  `json:"estimatedUsd,omitempty"`
	Used            int64     `json:"used"`
	Window          int64     `json:"window"`
	Model           string    `json:"model,omitempty"`
	Effort          string    `json:"effort,omitempty"`
	At              time.Time `json:"at,omitempty"`
}

// writeStatuslineUsageFile 原子写本会话的私有遥测快照。
func writeStatuslineUsageFile(path string, v contextUsageFile) {
	data, err := json.Marshal(v)
	if err != nil {
		return
	}
	tmp := path + ".tmp"
	if os.WriteFile(tmp, data, 0o600) != nil {
		return
	}
	_ = os.Rename(tmp, path)
}

func readStatuslineUsageFile(path string) (contextUsageFile, bool) {
	data, err := readRunOptionsFile(path)
	var value contextUsageFile
	if err != nil || len(data) > 4096 || json.Unmarshal(data, &value) != nil {
		return value, false
	}
	return value, true
}

// userClaudeStatusLine 找用户自己配的状态栏命令（claude 的先后：项目 local → 项目 → 用户）。
// 指回 statusline-tap 自己的不算（防止套娃）。
func userClaudeStatusLine(projectDir string) string {
	candidates := []string{}
	if projectDir != "" {
		candidates = append(candidates,
			filepath.Join(projectDir, ".claude", "settings.local.json"),
			filepath.Join(projectDir, ".claude", "settings.json"))
	}
	if configDir := claudeConfigDir(homeDir()); configDir != "" {
		candidates = append(candidates, filepath.Join(configDir, "settings.json"))
	}
	for _, path := range candidates {
		data, err := os.ReadFile(path)
		if err != nil || len(data) > 1<<20 {
			continue
		}
		var s struct {
			StatusLine *struct {
				Type    string `json:"type"`
				Command string `json:"command"`
			} `json:"statusLine"`
		}
		if json.Unmarshal(data, &s) != nil || s.StatusLine == nil {
			continue
		}
		command := strings.TrimSpace(s.StatusLine.Command)
		if s.StatusLine.Type != "command" || command == "" || strings.Contains(command, "statusline-tap") {
			return ""
		}
		return command
	}
	return ""
}

// ── 上报 ────────────────────────────────────────────────────────────────────

// contextReports 记每个会话上一次上报的（百分比整数位, 窗口）：只在用户看得出的变化时发帧。
var contextReports sync.Map

func contextReportKey(used, window int64) [3]int64 {
	pressure := int64(0)
	if used > 400000 {
		pressure = 1
	}
	return [3]int64{used * 100 / window, window, pressure}
}

// reportContextUsage 把一次读数送给 relay（有变化才发）。
func (p *ProcSupervisor) reportContextUsage(sessionID string, used, window int64) {
	if sessionID == "" || window <= 0 || used < 0 {
		return
	}
	key := contextReportKey(used, window)
	if prev, ok := contextReports.Load(sessionID); ok && prev.([3]int64) == key {
		return
	}
	f, err := wire.NewFrame(wire.TypeSessionContext, wire.SessionContext{SessionID: sessionID, Used: used, Window: window})
	if err != nil {
		return
	}
	p.emitNativeUsage(wire.SessionUsage{SessionID: sessionID, NativeSessionID: sessionID, EventID: "context", Kind: "context", Source: "native.context", ContextUsed: used, ContextWindow: window, At: time.Now().UTC()})
	contextReports.Store(sessionID, key)
	p.emit(f)
}

// codexTokenCount 认 codex 会话记录里的 token_count 事件：这一轮的上下文 = last_token_usage.total_tokens，
// 窗口 = model_context_window（2026-10-03 本机 codex 0.159.2 记录原文核对）。
func codexTokenCount(line []byte) (used, window int64, ok bool) {
	if !strings.Contains(string(line), `"token_count"`) {
		return 0, 0, false
	}
	var ev struct {
		Type    string `json:"type"`
		Payload struct {
			Type string `json:"type"`
			Info *struct {
				Last struct {
					Total int64 `json:"total_tokens"`
				} `json:"last_token_usage"`
				Window int64 `json:"model_context_window"`
			} `json:"info"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &ev) != nil || ev.Type != "event_msg" || ev.Payload.Type != "token_count" || ev.Payload.Info == nil {
		return 0, 0, false
	}
	if ev.Payload.Info.Window <= 0 || ev.Payload.Info.Last.Total < 0 {
		return 0, 0, false
	}
	return ev.Payload.Info.Last.Total, ev.Payload.Info.Window, true
}
