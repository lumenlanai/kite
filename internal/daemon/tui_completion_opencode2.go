package daemon

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

// ── OpenCode 2.x 的完成回调插件 ───────────────────────────────────────────────────────────
//
// 2.x 与 1.x 的插件契约不同（C48，实测 E6–E12/E33/E40）：
//   - 配置键是 `plugins`，值是**目录** URL（不是 1.x 的单文件 `plugin`）；
//   - 目录里放 `index.js`，默认导出 `{ id, setup(ctx) }`；
//   - 没有 `session.idle`：一轮结束是 `session.execution.succeeded`，等待是 `permission.asked/replied`，
//     事件在 `ev.data` 下，只带 `sessionID`；
//   - 根会话没有现成字段：`session.created` 不带 parentID，要 `ctx.session.get` 才知道。
// 插件与 1.x 一样只做「回报事实」：低频信号交给 `kite-daemon tui-event`，对话事件与换模型命令走常驻的
// 插件桥（`tui-event --signal bridge`）；归属与去重全在 daemon 侧。

const openCode2PluginDirName = "plugin"

// writeOpenCode2CompletionPlugin 在 dir 下写出 plugin/index.js，返回要并入进程环境的配置注入。
func writeOpenCode2CompletionPlugin(dir string, hookArgv []string, effort tuiCompletionEffort) ([]string, error) {
	pluginDir := filepath.Join(dir, openCode2PluginDirName)
	if err := os.Mkdir(pluginDir, 0o700); err != nil {
		return nil, fmt.Errorf("创建 OpenCode 完成插件目录: %w", err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "index.js"), []byte(openCode2CompletionPlugin(hookArgv, effort)), 0o600); err != nil {
		return nil, fmt.Errorf("写 OpenCode 完成插件: %w", err)
	}
	cfg := map[string]any{"plugins": []string{fileURL(pluginDir)}}
	data, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	return []string{"OPENCODE_CONFIG_CONTENT=" + string(data)}, nil
}

// openCode2CompletionPlugin 生成插件源码。hookArgv 是固定 argv 数组（无 shell 拼接）。
//
// 深度（C49）的三件事都在这里：
//   - 首条消息发出前校验「这个模型确实有这一档」，再 ctx.session.switchModel（E29：不校验会被服务端
//     接受、下一轮才失败）；
//   - 同档也主动读回；切换后的 session.model.selected 同样只采纳实际档位（不另起探测进程）；
//   - 经 tui-event 把 {requested, effective, state} 交给 daemon。续接（resumed）不切档——以会话库为准（E31）。
func openCode2CompletionPlugin(hookArgv []string, effort tuiCompletionEffort) string {
	args, _ := json.Marshal(hookArgv)
	requestedModel, _ := json.Marshal(effort.Model)
	requestedEffort, _ := json.Marshal(effort.Effort)
	if effort.Model == "" {
		requestedModel = []byte("null")
	}
	if effort.Effort == "" {
		requestedEffort = []byte("null")
	}
	return fmt.Sprintf(`import { spawn } from "node:child_process"

const kiteArgv = %s
const requestedModel = %s
const requestedEffort = %s
const resumed = %t
const MCP_POLL_MS = 1000
const MCP_POLL_MAX = 15
// Same 30 s window as the OpenCode MCP readback; an unknown effort level only reports rejected, never a made-up confirmed.
const EFFORT_READBACK_DEADLINE_MS = %d
const effortDeadlines = new Map()
const roots = new Map()
const announced = new Set()
// Effort state: armed = switch issued, waiting for session.model.selected; settled = first verdict reached.
const armed = new Set()
const settled = new Map()
const lastEffective = new Map()
const lastState = new Map()
const usageSteps = new Map()
// Same rule as wire.EffortValueValid: starts with a lowercase letter or digit, only lowercase letters, digits, _ and -, at most 32.
const validEffort = (value) => typeof value === "string" && /^[a-z0-9][a-z0-9_-]{0,31}$/.test(value)

const emit = (signal, payload) => new Promise((resolve) => {
  try {
    const child = spawn(kiteArgv[0], [...kiteArgv.slice(1), "--signal", signal], { stdio: ["pipe", "ignore", "ignore"] })
    child.on("error", () => resolve())
    child.on("close", () => resolve())
    child.stdin.on("error", () => {})
    child.stdin.end(JSON.stringify({ kiteV: 2, ...payload, kiteObservedAt: Date.now() }))
  } catch {
    resolve()
  }
})

// Plugin bridge (KZ2 §3.3): conversation events and model-switch commands share one resident child process instead of one process per event (W2).
// If the bridge drops, restart it on the next event; the first conv-part line on every new bridge is a replay, so the daemon re-pulls the export to fill gaps (B1/B4).
let bridge = null
let onBridgeCommand = () => {}
const startBridge = () => {
  try {
    const child = spawn(kiteArgv[0], [...kiteArgv.slice(1), "--signal", "bridge"], { stdio: ["pipe", "pipe", "ignore"], windowsHide: true })
    const b = { child, alive: true, replayed: new Set() }
    const down = () => {
      b.alive = false
      if (bridge === b) bridge = null
    }
    child.on("error", down)
    child.on("close", down)
    child.stdin.on("error", down)
    let buf = ""
    child.stdout.setEncoding("utf8")
    child.stdout.on("data", (chunk) => {
      buf += chunk
      for (let at = buf.indexOf("\n"); at >= 0; at = buf.indexOf("\n")) {
        const line = buf.slice(0, at)
        buf = buf.slice(at + 1)
        try {
          const msg = JSON.parse(line)
          if (msg && typeof msg.cmd === "string") void onBridgeCommand(msg)
        } catch {
          // Unknown or malformed line: ignore
        }
      }
    })
    bridge = b
    return b
  } catch {
    return null
  }
}
const toBridge = (msg) => {
  let b = bridge
  if (!b || !b.alive) b = startBridge()
  if (!b) return
  try {
    if (msg.kind === "conv-part" && msg.sessionID && !b.replayed.has(msg.sessionID)) {
      b.replayed.add(msg.sessionID)
      if (!msg.replay) b.child.stdin.write(JSON.stringify({ kind: "conv-part", sessionID: msg.sessionID, replay: true }) + "\n")
    }
    b.child.stdin.write(JSON.stringify(msg) + "\n")
  } catch {
    b.alive = false
    if (bridge === b) bridge = null
  }
}

const sameModel = (a, b) => !!a && !!b && a.id === b.id && a.providerID === b.providerID

const parseModelString = (value) => {
  if (!value || typeof value !== "string") return null
  const at = value.indexOf("/")
  if (at <= 0 || at === value.length - 1) return null
  return { id: value.slice(at + 1), providerID: value.slice(0, at), variant: "" }
}

const parseModel = (raw) => {
  if (!raw || typeof raw !== "object") return null
  const id = raw.id || raw.modelID || raw.modelId || ""
  const providerID = raw.providerID || raw.providerId || raw.provider || ""
  if (!id || !providerID) return null
  return { id: String(id), providerID: String(providerID), variant: raw.variant ? String(raw.variant) : "" }
}

const readSessionModel = async (ctx, sessionID) => {
  try {
    const res = await ctx.session.get({ sessionID })
    const info = (res && res.data) || res || {}
    return parseModel(info.model)
  } catch {
    return null
  }
}

const emitEffort = async (sessionID, state, effective) => {
  const clean = validEffort(effective) ? effective : ""
  await emit("effort", {
    type: "session.effort_state",
    sessionID,
    requested: requestedEffort || "",
    effective: clean,
    state,
  })
}

const settle = async (sessionID, state, effective) => {
  clearTimeout(effortDeadlines.get(sessionID))
  effortDeadlines.delete(sessionID)
  if (!settled.has(sessionID)) settled.set(sessionID, true)
  const clean = validEffort(effective) ? effective : ""
  if (lastEffective.get(sessionID) === clean && lastState.get(sessionID) === state) return
  lastEffective.set(sessionID, clean)
  lastState.set(sessionID, state)
  await emitEffort(sessionID, state, clean)
}

const variantExists = async (ctx, model, variant) => {
  try {
    const res = await ctx.model.list()
    const rows = (res && res.data) || res || []
    for (const row of rows) {
      const candidate = parseModel(row)
      if (!sameModel(candidate, model)) continue
      const variants = Array.isArray(row.variants) ? row.variants : []
      return variants.some((item) => String((item && item.id) || item || "") === variant)
    }
    return false
  } catch {
    return null // Unknown: keep requested and allow a later prompt to retry.
  }
}

export default {
  id: "kite-completion",
  setup(ctx) {
    const abort = new AbortController()
    let rootID = ""
    // In-conversation model switch (§2.4 M2/M3): check the target is listed and has this effort level, then switch; the verdict only trusts the readback after session.model.selected.
    const switching = new Map()
    onBridgeCommand = async (msg) => {
      if (msg.cmd !== "switch-model" || typeof msg.requestId !== "string") return
      const sessionID = rootID
      const reply = (extra) => toBridge({ kind: "switch-result", requestId: msg.requestId, sessionID, ...extra })
      if (!sessionID) return reply({ state: "rejected", reason: "session_unknown" })
      let target = null
      if (msg.modelID && msg.providerID) target = { id: String(msg.modelID), providerID: String(msg.providerID) }
      else target = await readSessionModel(ctx, sessionID)
      let row = null
      try {
        const res = await ctx.model.list()
        for (const item of (res && res.data) || res || []) {
          if (target && sameModel(parseModel(item), target)) {
            row = item
            break
          }
        }
      } catch {
        row = null
      }
      if (!target || !row) return reply({ state: "rejected", reason: "model_not_listed" })
      const variants = Array.isArray(row.variants) ? row.variants.map((item) => String((item && item.id) || item || "")) : []
      const variant = msg.variant && variants.includes(String(msg.variant)) ? String(msg.variant) : ""
      switching.set(sessionID, { requestId: msg.requestId, target: { ...target, variant } })
      try {
        await ctx.session.switchModel({ sessionID, model: { id: target.id, providerID: target.providerID, variant } })
        reply({ state: "armed", model: { ...target, variant } })
      } catch {
        switching.delete(sessionID)
        reply({ state: "rejected", reason: "switch_failed" })
      }
    }
    // Read back the actual model and effort once at session start (C8), then after every root-session session.model.selected (M5), whether or not an effort was requested.
    const reportModelState = async (sessionID) => {
      const actual = await readSessionModel(ctx, sessionID)
      if (actual) toBridge({ kind: "model-state", sessionID, model: actual })
    }
    startBridge()

    // If the root can't be determined, treat it as not the root: better to miss a reminder than to send a wrong one.
    const isRoot = async (sessionID) => {
      if (!sessionID) return false
      if (roots.has(sessionID)) return roots.get(sessionID)
      let root = false
      try {
        const res = await ctx.session.get({ sessionID })
        const info = (res && res.data) || res || {}
        root = !info.parentID
      } catch {
        return false
      }
      roots.set(sessionID, root)
      return root
    }

    const announceRoot = async (sessionID) => {
      if (announced.has(sessionID) || !(await isRoot(sessionID))) return
      announced.add(sessionID)
      rootID = sessionID
      void reportModelState(sessionID)
      await emit("native-session", { type: "session.root", sessionID })
    }

    const settleReadback = async (sessionID) => {
      const actual = await readSessionModel(ctx, sessionID)
      if (abort.signal.aborted || !actual) return // The deadline gives an unknown readback a final state; the requested value must never stand in for the actual one.
      const wanted = parseModelString(requestedModel)
      const matches = (!wanted || sameModel(actual, wanted)) && actual.variant === requestedEffort
      await settle(sessionID, matches ? "confirmed" : "rejected", actual.variant)
    }

    // Start the clock on the first attempt, including when session.get / model.list fail or hang; retries don't extend the window.
    const armEffortDeadline = (sessionID) => {
      if (effortDeadlines.has(sessionID)) return
      effortDeadlines.set(sessionID, setTimeout(() => {
        effortDeadlines.delete(sessionID)
        if (!abort.signal.aborted && !settled.has(sessionID)) void settle(sessionID, "rejected", "")
      }, EFFORT_READBACK_DEADLINE_MS))
    }

    // Before the first message: switch the effort level only once. Don't switch when no effort was requested or when resuming (per the session store).
    const applyRequestedEffort = async (sessionID) => {
      if (!requestedEffort || settled.has(sessionID) || armed.has(sessionID)) return
      if (!effortDeadlines.has(sessionID)) {
        await emit("effort-armed", { type: "session.effort_armed", sessionID })
        armEffortDeadline(sessionID)
      }
      const current = await readSessionModel(ctx, sessionID)
      if (abort.signal.aborted || settled.has(sessionID) || !current) return // Later prompts may retry within the window; on timeout, report rejected as an unknown readback.
      if (resumed) {
        const state = current.variant === requestedEffort ? "confirmed" : "rejected"
        await settle(sessionID, state, current.variant)
        return
      }
      const wanted = parseModelString(requestedModel)
      if (wanted && !sameModel(current, wanted)) {
        armed.add(sessionID)
        await settle(sessionID, "rejected", current.variant)
        return
      }
      const available = await variantExists(ctx, current, requestedEffort)
      if (abort.signal.aborted || settled.has(sessionID) || available === null) return
      if (!available) {
        armed.add(sessionID)
        await settle(sessionID, "rejected", current.variant)
        return
      }
      armed.add(sessionID)
      if (current.variant === requestedEffort) {
        // The SDK may not emit model.selected for a same-level switch. Only skip the switch; still read the actual value separately.
        await settleReadback(sessionID)
        return
      }
      try {
        await ctx.session.switchModel({
          sessionID,
          model: { id: current.id, providerID: current.providerID, variant: requestedEffort },
        })
        // Real confirmation waits for session.model.selected; if the event never comes, the deadline lands on rejected.
      } catch {
        await settle(sessionID, "rejected", current.variant)
      }
    }

    const pollMcp = async () => {
      let last = {}
      for (let i = 0; i < MCP_POLL_MAX && !abort.signal.aborted; i++) {
        await new Promise((r) => setTimeout(r, MCP_POLL_MS))
        try {
          const res = await ctx.mcp.list()
          const rows = (res && res.data) || []
          last = {}
          for (const row of rows) last[String(row.name)] = String((row.status && row.status.status) || "unknown")
          const pending = rows.length === 0 || rows.some((row) => {
            const s = row.status && row.status.status
            return s === "connecting" || s === "pending"
          })
          if (!pending) break
        } catch {
          // If nothing can be read, wait for the next round; when time is up, report the last value actually read.
        }
      }
      await emit("mcp", { type: "mcp.state", mcp: last })
    }
    void pollMcp()

    ctx.session.hook("prompt", async (input) => {
      const sessionID = input && input.sessionID
      if (!sessionID) return
      // A child session's prompt must not rewrite the root session's effort state: identify the root first; if it can't be identified or isn't the root, do nothing.
      if (!(await isRoot(sessionID))) return
      await announceRoot(sessionID)
      await applyRequestedEffort(sessionID)
    })

    void (async () => {
      for await (const ev of ctx.event.subscribe({ signal: abort.signal })) {
        const d = ev.data || {}
        const sessionID = d.sessionID || (d.form && d.form.sessionID) || ""
        // Usage of every model call, child sessions included: one session.step.ended per step, keyed by message id and step number.
        if (ev.type === "session.step.ended" && sessionID && d.tokens && typeof d.tokens === "object") {
          const messageID = typeof d.assistantMessageID === "string" ? d.assistantMessageID : ""
          const stepKey = sessionID + "/" + messageID
          const step = (usageSteps.get(stepKey) || 0) + 1
          usageSteps.set(stepKey, step)
          if (usageSteps.size > 4096) usageSteps.delete(usageSteps.keys().next().value)
          const model = await readSessionModel(ctx, sessionID)
          toBridge({ kind: "usage", sessionID, messageID, step, model: model || undefined, cost: typeof d.cost === "number" ? d.cost : undefined, tokens: d.tokens, at: Date.now() })
        }
        if (sessionID && (ev.type.startsWith("session.") || ev.type.startsWith("permission.") || ev.type.startsWith("form.")) && await isRoot(sessionID)) {
          await announceRoot(sessionID)
          const event = { type: ev.type, data: d, at: Date.now() }
          const payload = { sessionID, event }
          // The socket envelope has its own overhead; oversized parts are repaired by export.
          if (Buffer.byteLength(JSON.stringify(payload), "utf8") > 1024 * 1024 - 4096) {
            toBridge({ kind: "conv-part", sessionID, replay: true })
          } else {
            toBridge({ kind: "conv-part", ...payload })
          }
        }
        if (ev.type === "session.model.selected") {
          if (!(await isRoot(sessionID))) continue
          await announceRoot(sessionID)
          const pending = switching.get(sessionID)
          if (pending) {
            switching.delete(sessionID)
            const actual = await readSessionModel(ctx, sessionID)
            const state = actual && sameModel(actual, pending.target) && actual.variant === pending.target.variant ? "applied" : "not_applied"
            toBridge({ kind: "switch-result", requestId: pending.requestId, sessionID, state, model: actual || undefined })
          }
          await reportModelState(sessionID)
          if (!requestedEffort || !sessionID) continue
          if (!settled.has(sessionID) && !armed.has(sessionID) && !resumed) continue
          // Both the first confirmation and later user effort changes are read from the API, never from event content or the requested value.
          await settleReadback(sessionID)
        } else if (ev.type === "session.execution.succeeded") {
          if (await isRoot(sessionID)) await emit("completed", { type: ev.type, sessionID })
        } else if (ev.type === "permission.asked" || ev.type === "permission.replied") {
          if (await isRoot(sessionID)) {
            await emit(ev.type === "permission.asked" ? "blocked" : "active", {
              type: ev.type,
              sessionID,
              permission: typeof d.permission === "string" ? d.permission : "",
            })
          }
        }
      }
    })()

    return () => {
      abort.abort()
      if (bridge) {
        try {
          bridge.child.stdin.end()
        } catch {
          // Already disconnected
        }
      }
      for (const timer of effortDeadlines.values()) clearTimeout(timer)
      effortDeadlines.clear()
    }
  },
}
`, string(args), string(requestedModel), string(requestedEffort), effort.Resumed, opencodeReadbackTimeout.Milliseconds())
}

var (
	// OpenCode 的会话 id 形如 ses_xxx；它会进 `--session <key>` 的 argv，所以只收这组字符。
	openCode2SessionIDRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)
	openCode2StatusRe    = regexp.MustCompile(`^[A-Za-z_-]{1,24}$`)
)

const (
	openCode2MCPMaxEntries = 16
	openCode2MCPMaxName    = 64
)

type openCode2Payload struct {
	V          int               `json:"kiteV"`
	Type       string            `json:"type"`
	SessionID  string            `json:"sessionID"`
	Permission string            `json:"permission"`
	ObservedAt int64             `json:"kiteObservedAt"`
	MCP        map[string]string `json:"mcp"`
	Requested  string            `json:"requested"`
	Effective  string            `json:"effective"`
	State      string            `json:"state"`
}

func parseOpenCode2Payload(payload []byte) (openCode2Payload, bool) {
	var p openCode2Payload
	if json.Unmarshal(payload, &p) != nil || p.V != 2 || p.ObservedAt <= 0 {
		return openCode2Payload{}, false
	}
	return p, true
}

// normalizeOpenCode2Outcome 解 2.x 插件交来的 completed / blocked / active 载荷。
// handled=false 表示这不是 2.x 载荷，调用方继续按 1.x 解。
func normalizeOpenCode2Outcome(signal string, payload []byte) (rec tuiCompletionRecord, handled, ok bool) {
	p, is2 := parseOpenCode2Payload(payload)
	if !is2 {
		return tuiCompletionRecord{}, false, false
	}
	if !openCode2SessionIDRe.MatchString(p.SessionID) {
		return tuiCompletionRecord{}, true, false
	}
	stamp := strconv.FormatInt(p.ObservedAt, 10)
	switch signal {
	case "completed":
		if p.Type != "session.execution.succeeded" {
			return tuiCompletionRecord{}, true, false
		}
		return tuiCompletionRecord{
			Outcome: "completed", EventID: "opencode:" + p.SessionID + ":" + stamp, StableID: true, Code: "completed",
		}, true, true
	case "blocked", "active":
		want := "permission.asked"
		if signal == "active" {
			want = "permission.replied"
		}
		if p.Type != want {
			return tuiCompletionRecord{}, true, false
		}
		return tuiCompletionRecord{
			Outcome: signal, Source: "vendor-hook", StableID: true,
			EventID: "opencode:" + signal + ":" + p.SessionID + ":" + stamp,
			Tool:    strings.TrimSpace(p.Permission),
		}, true, true
	}
	return tuiCompletionRecord{}, true, false
}

// normalizeOpenCode2Aux 解 2.x 插件的三类辅助载荷：根会话 id（native-session）、MCP 读回（mcp）与
// 深度确认（effort）。
func normalizeOpenCode2Aux(signal string, payload []byte) (tuiCompletionRecord, bool) {
	p, is2 := parseOpenCode2Payload(payload)
	if !is2 {
		return tuiCompletionRecord{}, false
	}
	stamp := strconv.FormatInt(p.ObservedAt, 10)
	switch signal {
	case "native-session":
		if p.Type != "session.root" || !openCode2SessionIDRe.MatchString(p.SessionID) {
			return tuiCompletionRecord{}, false
		}
		return tuiCompletionRecord{
			Outcome: "native-session", EventID: "opencode:root:" + p.SessionID, StableID: true,
			NativeSessionID: p.SessionID,
		}, true
	case "effort-armed":
		if p.Type != "session.effort_armed" || !openCode2SessionIDRe.MatchString(p.SessionID) {
			return tuiCompletionRecord{}, false
		}
		return tuiCompletionRecord{Outcome: "effort-armed", NativeSessionID: p.SessionID,
			EventID: "opencode:effort-armed:" + p.SessionID, StableID: true}, true
	case "effort":
		if p.Type != "session.effort_state" || (p.State != "confirmed" && p.State != "rejected" && p.State != "requested") {
			return tuiCompletionRecord{}, false
		}
		effective := strings.TrimSpace(p.Effective)
		if !wire.EffortValueValid(effective) {
			effective = ""
		}
		requested := strings.TrimSpace(p.Requested)
		if !wire.EffortValueValid(requested) {
			requested = ""
		}
		return tuiCompletionRecord{
			Outcome: "effort", EventID: "opencode:effort:" + p.SessionID + ":" + stamp, StableID: true,
			NativeSessionID: p.SessionID,
			EffortState:     p.State, EffortRequested: requested, EffortEffective: effective,
		}, true
	case "mcp":
		if p.Type != "mcp.state" {
			return tuiCompletionRecord{}, false
		}
		states := make(map[string]string, len(p.MCP))
		for name, status := range p.MCP {
			if len(states) >= openCode2MCPMaxEntries {
				break
			}
			if name == "" || len(name) > openCode2MCPMaxName || !openCode2StatusRe.MatchString(status) {
				continue
			}
			states[name] = status
		}
		return tuiCompletionRecord{
			Outcome: "mcp", EventID: "opencode:mcp:" + stamp, StableID: true, MCP: states,
		}, true
	}
	return tuiCompletionRecord{}, false
}
