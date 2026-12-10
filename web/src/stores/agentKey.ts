// DeepSeek 密钥的全站状态：填写 / 更换的弹框、停止使用，以及「读一次 keySupport」。
//
// 三处入口（机器设置的 DeepSeek 一行、换模型小卡、新建会话）、会话里的失败消息和「等你决定」里的两种卡，
// 都经这一个仓库：同一份状态、同一套操作，不会各画各的。
//
// 这里没有任何过渡显示：界面画的永远是 relay 机群快照里的 agentKey（relay 只有一个答案，一变就广播）。
// 填写 / 更换完成、窗口重新获得焦点、打开机器设置、打开新建时各读一次 keySupport，只是请 relay 现问一次密钥保管应用，
// 读到的东西不覆盖界面。
//
// 停止使用：点一下就生效，没有确认框，也没有撤销；请求恰好发一次，operationId 由这一次点击生成。
// 密钥保管应用不可达时如实失败（「暂时没能停止，请稍后再试」），状态不变，不自动补停，用户再点一次。
import { defineStore } from 'pinia'
import { ref } from 'vue'
import { AgentKeyError, fetchKeySupport, stopAgentKey } from '../api/agentKey'
import { refreshAgentRunOptions } from '../api/agentRunOptions'
import { ecoProductUrl } from '../api/config'
import { toast } from '../composables/useToast'
import { SURFACE, surfaceVisible } from '@lumenlanai/kite-web/surface'
import { currentAgentKeyWords } from '../composables/useAgentKeyWords'
import type { AgentKeySupport, AgentKeyVersion, KeySupport, MachineKeyActionName } from '../wire/events'

// 自动「重新读取可选模型」：同一台电脑 5 分钟内最多 3 次，与服务端的频率限制同口径；被限流就算了，不重试。
const READ_WINDOW_MS = 5 * 60_000
const READ_BURST = 3

/** 同一把钥匙的唯一判据：授权编号 + 保险箱版本（设计 I3）。没有就返回空串。 */
function keyVersionOf(agentKey: AgentKeySupport | undefined | null): string {
  const v = agentKey?.account.keyVersion
  return v ? `${v.bindingId}:${v.vaultVersion}` : ''
}

export const useAgentKeyStore = defineStore('agentKey', () => {
  // expected：打开时这台电脑看到的那把钥匙（授权编号 + 保险箱版本）；核心自带的填写框提交时带上，钥匙在这期间变了服务端就回冲突。
  // silent：打开的地方保存后自己会说（例如对话里带「重发」的那条提示），填写框就不再说一遍。
  const dialog = ref<{ agent: string; intent: 'setup' | 'replace'; expected: AgentKeyVersion | null; silent: boolean } | null>(null)
  /** 最近一次停止使用的结果与它针对的授权：成功提示随事实撤回（授权已经不是它了才说「已停止」）。 */
  const stopNote = ref<'' | 'ok' | 'failed'>('')
  const stopping = ref(false)
  const stoppedBinding = ref('')
  let openedMachine = ''
  let openedAgent = ''
  // 最近一次操作针对的智能体：只用来选文案里的名字。
  let lastAgent = ''
  // 打开填写框的那一处想在保存成功后做的事（比如「再发一次刚才那条」）；只在这一次保存里有效。
  let onSaved: (() => void) | null = null
  // 已经替「这台电脑 × 这一把钥匙」发过读取的记号，以及每台电脑最近的发送时刻（频率闸）。
  const readSent = new Set<string>()
  const readAt = new Map<string, number[]>()
  let refreshing: Promise<KeySupport | null> | null = null

  const words = () => currentAgentKeyWords(lastAgent)

  /**
   * 请 relay 现问一次密钥保管应用（窗口重新获得焦点 / 打开机器设置 / 打开新建 / 填写完成时各一次）。
   * 返回读到的 keySupport 只给调用方当事实用（比如判断钥匙是不是换了），界面不拿它覆盖机群快照。
   * 同一时刻只有一个在路上；读不到返回 null，不打扰用户。
   */
  function refreshSupport(): Promise<KeySupport | null> {
    if (!surfaceVisible(SURFACE.agentKeySupport)) return Promise.resolve(null)
    if (refreshing) return refreshing
    refreshing = (async () => {
      try {
        return await fetchKeySupport()
      } catch {
        return null
      }
    })().finally(() => {
      refreshing = null
    })
    return refreshing
  }

  /**
   * 停止使用的一句结果，随事实撤回：
   * - 成功：只在账号现在确实没有保存的密钥（A0）时说「已停止」；之后又保存了新的，这句就不再说；
   * - 失败：只在那一条授权还在时说「没能停止」；它已经不在了（别处停了 / 换了），这句就撤掉。
   */
  function stoppedNoteFor(agentKey: AgentKeySupport | undefined | null): '' | 'ok' | 'failed' {
    if (!stopNote.value) return ''
    if (stopNote.value === 'ok') return agentKey?.account.state === 'A0' ? 'ok' : ''
    return agentKey?.account.keyVersion?.bindingId === stoppedBinding.value ? 'failed' : ''
  }

  // ── 填写 / 更换：打开填写框（版本在插槽 agentKey.fill 给的，或核心自带的输入框）──
  function openDialog(agent: string, intent: 'setup' | 'replace', machineId = '', saved: (() => void) | null = null, expected: AgentKeyVersion | null = null) {
    openedMachine = machineId
    openedAgent = agent
    lastAgent = agent
    onSaved = saved
    dialog.value = { agent, intent, expected, silent: !!saved }
  }
  function closeDialog() {
    dialog.value = null
    onSaved = null
  }
  /** 框里的结果只用来关框；状态以 relay 的快照为准，这里只请它现问一次，再替打开框的那台电脑读一次可选模型。 */
  async function onDialogDone(written?: boolean) {
    dialog.value = null
    const machineId = openedMachine
    const agent = openedAgent
    const saved = onSaved
    onSaved = null
    const support = await refreshSupport()
    // 只有这次确实写进去了才回调（对话页据此说「已保存」并给「再发一次」）；冲突 / 卡不在只读回，不报成功。
    if (written !== false) saved?.()
    // 密钥刚填好 / 换好：只替打开填写框的这台电脑读一次可选模型，电脑才会去取这把密钥；其它电脑不动。
    if (machineId && agent) readModelsOnce(machineId, agent, support?.agentKey)
  }

  /**
   * 替这台电脑的这一家智能体发一次「重新读取可选模型」（与机器设置里的同一个请求）。
   * 同一台电脑、同一把钥匙（授权编号 + 保险箱版本）只发一次；钥匙不可用就不发；频率超限或请求失败都不重试。
   */
  function readModelsOnce(machineId: string, agent: string, agentKey: AgentKeySupport | null | undefined): boolean {
    if (agentKey?.account.state !== 'A1') return false
    const version = keyVersionOf(agentKey)
    if (!version) return false
    const mark = `${machineId}|${version}`
    if (readSent.has(mark)) return false
    const now = Date.now()
    const recent = (readAt.get(machineId) ?? []).filter((at) => now - at < READ_WINDOW_MS)
    if (recent.length >= READ_BURST) return false
    readAt.set(machineId, [...recent, now])
    readSent.add(mark)
    void refreshAgentRunOptions(machineId, agent).catch(() => undefined)
    return true
  }

  // ── 停止使用：点一下就生效，只发一次请求，如实报告结果 ──
  async function stop(agent: string, support: KeySupport | undefined | null) {
    lastAgent = agent
    const caps = support?.agentKey?.actions
    // 停的是这一条授权（编号），不是「当前那一条」。最近一次确知有授权但没有编号时，退回旧形状里的编号。
    const bindingId = support?.agentKey?.account.keyVersion?.bindingId ?? support?.binding.bindingId
    if (!caps?.canStop || !bindingId || stopping.value) return
    stopping.value = true
    stoppedBinding.value = bindingId
    stopNote.value = ''
    try {
      await stopAgentKey({ bindingId }, newOperationId())
      stopNote.value = 'ok'
    } catch (e) {
      const err = e instanceof AgentKeyError ? e : new AgentKeyError('request_unavailable')
      if (err.transient) {
        stopNote.value = 'failed'
      } else {
        toast(errorText(err.code), 4000, 'error')
        // 授权刚变过：请 relay 现问一次，界面会跟着快照走。
        void refreshSupport()
      }
    } finally {
      stopping.value = false
    }
  }
  function errorText(code: string): string {
    const e = words().err
    if (code === 'unauthorized') return e.unauthorized
    if (code === 'conflict') return e.busy
    if (code === 'not_found') return e.gone
    return e.fallback
  }

  // ── 三处入口共用的动作分派 ──
  // update（去更新云鸢）由各处自己接，那是它们已有的流程；其余在这里统一处理。
  // ctx.agent：这一行的智能体编号，由调用方从有 keySupport 的那一行传入。
  function handle(action: MachineKeyActionName, ctx: { agent: string; machineId: string; support: KeySupport | undefined | null; onSaved?: () => void }) {
    lastAgent = ctx.agent
    switch (action) {
      case 'setup':
        return openDialog(ctx.agent, 'setup', ctx.machineId, ctx.onSaved, ctx.support?.agentKey?.account.keyVersion ?? null)
      case 'replace':
        return openDialog(ctx.agent, 'replace', ctx.machineId, ctx.onSaved, ctx.support?.agentKey?.account.keyVersion ?? null)
      case 'stop':
        return void stop(ctx.agent, ctx.support)
      case 'retry':
        return void refreshSupport()
      case 'refresh_models':
        return void refreshAgentRunOptions(ctx.machineId, ctx.agent).catch(() => undefined)
      case 'manage_keytail': {
        const url = ecoProductUrl('keytail')
        if (url) window.open(url, '_blank', 'noopener,noreferrer')
        return
      }
      case 'login':
        return void toast(words().loginHint)
      default:
        return
    }
  }

  function $reset() {
    dialog.value = null
    stopNote.value = ''
    stopping.value = false
    stoppedBinding.value = ''
    openedMachine = ''
    openedAgent = ''
    lastAgent = ''
    onSaved = null
    refreshing = null
    readSent.clear()
    readAt.clear()
  }

  return { dialog, stopNote, stopping, refreshSupport, stoppedNoteFor, openDialog, closeDialog, onDialogDone, readModelsOnce, stop, handle, $reset }
})

function newOperationId(): string {
  const c = globalThis.crypto
  if (c && typeof c.randomUUID === 'function') return c.randomUUID()
  const b = new Uint8Array(16)
  c.getRandomValues(b)
  return Array.from(b, (x) => x.toString(16).padStart(2, '0')).join('')
}
