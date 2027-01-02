import { computed, onScopeDispose, reactive, ref, watch } from 'vue'
import { defineStore } from 'pinia'
import { config } from '../api/config'
import { kite } from '../api/ws'
import { listSSHServers } from '../api/sshServers'
import { createSessionStarter } from '../composables/useSessionStarter'
import { t, tn, type MessageKey } from '../i18n'
import { isForeignSession } from '../util/sessionCodename'
import type { SessionError, ShellProfile, SSHHostKeyFacts } from '../wire/events'
import type { SSHServerView } from '../wire/sshServers'
import type { Session } from '../wire/view'
import { useAuthStore } from './auth'
import { useFleetStore } from './fleet'
import { useSessionStore } from './session'

export type DockTarget = ({ name?: string } & (
  | { kind: 'device'; machineId: string; workspace?: string; shellProfile?: ShellProfile }
  | { kind: 'ssh' | 'host'; serverId: string; server?: SSHServerView }
))
export type TermPhase = 'connecting' | 'live' | 'unreachable' | 'credential' | 'local' | 'refused' | 'ended'
export interface TermTab {
  id: string
  target: DockTarget
  sid?: string
  requestId?: string
  phase: TermPhase
  startedAt: number
  color: number
  error?: string
  endCode?: string
  suspended?: boolean
}
export const TAB_LIMIT = 6
const palette = ['--azure-ink', '--dk-host-ink', '--gold-ink', '--verm-ink', '--dk-ctr-ink', '--dk-server-ink']
export const terminalColor = (color: number) => `var(${palette[color % palette.length]})`
export const targetKey = (target: DockTarget) => target.kind === 'device' ? `term:pc:${target.machineId}` : `term:srv:${target.serverId}`
export const terminalOpen = (s: Session) => !s.endedAt && (s.running || !!s.suspendedAt)
const terminalKind = (s: Session) => s.kind === 'ssh' || s.kind === 'shell'
export function ownTerminal(s: Session, owner: string, deviceOwned?: boolean) {
  if (!terminalKind(s) || s.operator || isForeignSession(s) || (s.machineId && deviceOwned === false)) return false
  return !s.startedBy || s.startedBy === owner || (!owner && config.mock)
}
export const sessionCountText = (n: number) => tn('terminal.sessions', n, { n })
export const terminalStatus = (tab: Pick<TermTab, 'phase' | 'suspended'>) =>
  t(tab.suspended ? 'terminal.suspended' : `terminal.status.${tab.phase}`)
export function terminalEndedText(code?: string) {
  switch (code) {
    case 'idle_timeout': return t('terminal.ended.idle')
    case 'closed': return t('terminal.ended.closed')
    case 'exited': return t('terminal.ended.exited')
    case 'connection_lost': case 'relay_restart': return t('terminal.ended.connection')
    case 'access_revoked': return t('terminal.ended.access')
    default: return t('terminal.ended.default')
  }
}

export const useTerminalDockStore = defineStore('terminalDock', () => {
  const fleet = useFleetStore()
  const session = useSessionStore()
  const auth = useAuthStore()
  const tabs = ref<TermTab[]>([])
  const active = ref('')
  const open = ref(false)
  const full = ref(false)
  const limitTip = ref(false)
  const inline = ref('')
  const endFailures = ref(0)
  const confirmation = ref<{ ids: string[]; count: number; tab?: TermTab }>()
  const hostKey = ref<{ tabId: string; server: SSHServerView; facts: SSHHostKeyFacts; changed: boolean }>()
  const colors = ref<Record<string, number>>({})
  const cancelled = new Map<string, number>()
  const received = new Set<string>()
  const starts = new Map<string, () => void>()
  const ending = reactive(new Map<string, Promise<boolean>>())
  let account = auth.user?.id ?? ''
  let serial = 0
  let limitTimer: ReturnType<typeof setTimeout> | undefined
  let failureTimer: ReturnType<typeof setTimeout> | undefined
  let stopOutcome: (() => void) | undefined

  const activeTab = computed(() => tabs.value.find((tab) => tab.id === active.value))
  const openTabs = computed(() => tabs.value.filter((tab) => tab.phase === 'live' || tab.phase === 'connecting'))
  const countFor = (target: DockTarget) => openTabs.value.filter((tab) => targetKey(tab.target) === targetKey(target)).length

  const colorKey = () => account ? `kite.term.colors.${account}` : ''
  function readColors() {
    try {
      const key = colorKey()
      if (!key) return {}
      const saved: unknown = JSON.parse(localStorage.getItem(key) ?? '{}')
      if (!saved || typeof saved !== 'object' || Array.isArray(saved)) return {}
      return Object.fromEntries(Object.entries(saved).filter(([, color]) => Number.isInteger(color) && color >= 0 && color < TAB_LIMIT))
    } catch { return {} }
  }
  function saveColors() {
    try {
      const key = colorKey()
      if (key) localStorage.setItem(key, JSON.stringify(colors.value))
    } catch { /* Tab colors still work in this window. */ }
  }
  function syncColors(event: StorageEvent) {
    if (event.key !== colorKey()) return
    colors.value = readColors()
    for (const tab of tabs.value) {
      if (tab.sid && colors.value[tab.sid] !== undefined) tab.color = colors.value[tab.sid]!
    }
  }
  if (typeof window !== 'undefined') window.addEventListener('storage', syncColors)

  function nextColor() {
    const used = new Set(openTabs.value.map((tab) => tab.color))
    const free = palette.findIndex((_, index) => !used.has(index))
    return free < 0 ? openTabs.value.length % TAB_LIMIT : free
  }
  function pin(tab: TermTab, keepColor = false) {
    if (!tab.sid) return
    const saved = colors.value[tab.sid]
    if (saved !== undefined && !keepColor) tab.color = saved
    colors.value[tab.sid] = tab.color
    saveColors()
  }
  function unpin(sid?: string) {
    if (!sid || colors.value[sid] === undefined) return
    delete colors.value[sid]
    saveColors()
  }
  function colorOf(sid: string) {
    return tabs.value.find((tab) => tab.sid === sid)?.color ?? colors.value[sid] ?? 0
  }
  function targetName(target: DockTarget) {
    const machine = target.kind === 'device' ? fleet.machines.find((m) => m.id === target.machineId) : undefined
    return target.name || machine?.displayName || machine?.hostname
      || t(`terminal.kind.${target.kind}`)
  }
  function sessionTarget(s: Session): DockTarget {
    const name = s.target?.name
    return s.serverId
      ? { kind: s.target?.kind === 'host' || s.kind === 'shell' ? 'host' : 'ssh', serverId: s.serverId, name }
      : { kind: 'device', machineId: s.machineId, workspace: s.workspace, name }
  }
  function tabLabel(tab: TermTab) {
    const directory = tab.sid ? session.terminalDirectory[tab.sid]?.name : ''
    if (directory) return directory
    const index = tabs.value.filter((other) => targetKey(other.target) === targetKey(tab.target)).indexOf(tab)
    return index > 0 ? `${targetName(tab.target)} · ${index + 1}` : targetName(tab.target)
  }
  function tabTitle(tab: TermTab) {
    const path = tab.sid && session.terminalDirectory[tab.sid]?.path
    return [targetName(tab.target), path].filter(Boolean).join(' · ')
  }
  function add(target: DockTarget, phase: TermPhase, startedAt = Date.now()) {
    const tab = reactive<TermTab>({ id: String(++serial), target, phase, color: nextColor(), startedAt })
    const key = targetKey(target)
    const index = tabs.value.map((other) => targetKey(other.target)).lastIndexOf(key)
    tabs.value.splice(index < 0 ? tabs.value.length : index + 1, 0, tab)
    return tab
  }
  function select(tab: TermTab) {
    active.value = tab.id
    open.value = true
  }
  function collapse() {
    open.value = false
    limitTip.value = false
    hostKey.value = undefined
  }
  function showLimit() {
    open.value = true
    if (!activeTab.value && openTabs.value[0]) active.value = openTabs.value[0].id
    limitTip.value = true
    clearTimeout(limitTimer)
    limitTimer = setTimeout(() => { limitTip.value = false }, 4000)
  }

  function stopStart(tab: TermTab, cancel: boolean) {
    if (cancel && tab.requestId) {
      for (const [request, expires] of cancelled) if (expires < Date.now()) cancelled.delete(request)
      // The relay may still finish a launch after the user closes the tab.
      cancelled.set(tab.requestId, Date.now() + 10 * 60_000)
    }
    starts.get(tab.id)?.()
    starts.delete(tab.id)
    delete tab.requestId
  }
  function removeTab(tab: TermTab) {
    const index = tabs.value.indexOf(tab)
    if (index < 0) return
    stopStart(tab, !tab.sid)
    if (hostKey.value?.tabId === tab.id) hostKey.value = undefined
    unpin(tab.sid)
    tabs.value.splice(index, 1)
    if (active.value === tab.id) active.value = tabs.value[Math.min(index, tabs.value.length - 1)]?.id ?? ''
    if (!tabs.value.length) collapse()
  }
  function findHostKeyServer(serverId: string): Promise<SSHServerView | undefined> {
    return (async () => {
      let cursor: string | undefined
      do {
        const page = await listSSHServers(cursor)
        const server = page.servers.find((entry) => entry.serverId === serverId)
        if (server) return server
        if (page.next === cursor) break
        cursor = page.next
      } while (cursor)
    })()
  }
  function failed(tab: TermTab, outcome: SessionError) {
    const code = outcome.code ?? ''
    const target = tab.target
    const machine = target.kind === 'device' ? fleet.machines.find((m) => m.id === target.machineId) : undefined
    const messages: Record<string, MessageKey> = {
      machine_offline: 'shellEntry.offline',
      terminal_off: 'shellEntry.hostNotEnabled',
      shell_not_granted: tab.target.kind === 'host' ? 'shellEntry.hostAdminOnly' : 'shellEntry.sharedNotAllowed',
      shell_owner_only: 'shellEntry.sharedNotAllowed',
      ssh_terminal_not_granted: 'shellEntry.sharedNotAllowed',
      shell_disabled: tab.target.kind === 'host' ? 'shellEntry.hostNotEnabled'
        : machine?.shellOffReason === 'update_required' ? 'shellEntry.needsUpdate' : 'shellEntry.localOff',
      ssh_session_limit: 'terminal.error.limit',
      ssh_dial_rate_limited: 'terminal.error.rate',
      plan_quota_exhausted: 'terminal.error.plan',
      hosted_terminal_unavailable: 'terminal.error.unavailable',
      server_stopped: 'terminal.stopped',
      server_joining: 'terminal.joining',
      ssh_host_key_unverified: 'sshsrv.trust.title',
      ssh_host_key_changed: 'sshsrv.trust.changed',
    }
    if (['ssh_unreachable', 'ssh_timeout', 'ssh_dial_denied'].includes(code)) tab.phase = 'unreachable'
    else if (['ssh_auth_failed', 'ssh_credential_missing', 'server_credential_not_shared'].includes(code)) tab.phase = 'credential'
    else if (tab.target.kind !== 'device' && !['send_failed', 'op_password_required', 'ssh_host_key_unverified', 'ssh_host_key_changed'].includes(code)) tab.phase = 'refused'
    else tab.phase = 'local'
    const facts = outcome.hostKey
    const request = tab.requestId
    if (facts && tab.target.kind === 'ssh' && (code === 'ssh_host_key_unverified' || code === 'ssh_host_key_changed')) {
      void Promise.resolve(tab.target.server ?? findHostKeyServer(tab.target.serverId)).then((server) => {
        if (server && tabs.value.includes(tab) && tab.requestId === request && open.value) {
          hostKey.value = { tabId: tab.id, server, facts, changed: code === 'ssh_host_key_changed' }
        }
      }).catch(() => { /* The tab still presents the localized error and retry. */ })
    }
    const key = Object.prototype.hasOwnProperty.call(messages, code) ? messages[code] : undefined
    tab.error = key ? t(key) : t('terminal.error.unavailable')
    return tab.error
  }
  function settledStart(tab: TermTab, sid: string) {
    tab.sid = sid
    tab.phase = 'live'
    if (fleet.hasSession(sid)) received.add(sid)
    pin(tab, true)
    stopStart(tab, false)
  }
  function launch(tab: TermTab, onStarted?: (sid: string) => void) {
    stopOutcome ??= kite.onSessionStartOutcome((outcome) => {
      if (!('message' in outcome) && outcome.sessionId) killCancelled(outcome.requestId, outcome.sessionId)
    })
    const target = tab.target
    const starter = createSessionStarter({
      trackSelection: false,
      onSent: (requestId) => { tab.requestId = requestId },
      onStarted: (sid) => {
        settledStart(tab, sid)
        onStarted?.(sid)
      },
      failureText: (outcome) => failed(tab, outcome),
    })
    const stop = watch(starter.phase, (phase) => {
      if (phase === 'unconfirmed' || (phase === 'failed' && tab.phase === 'connecting')) {
        tab.phase = 'local'
        tab.error = phase === 'unconfirmed' ? t('newTerm.stateUnconfirmed')
          : starter.error.value === t('newTerm.startCancelled') ? t('terminal.error.password') : t('err.opPassword.status')
      }
    })
    starts.set(tab.id, () => { stop(); starter.dispose() })
    void starter.start(target.kind === 'device'
      ? { machineId: target.machineId, workspace: target.workspace ?? '', shell: true, shellProfile: target.shellProfile }
      : { machineId: '', serverId: target.serverId, ssh: target.kind === 'ssh', workspace: '', shell: true })
  }
  function startNew(target: DockTarget, opts: { show?: 'inline'; onStarted?: (sid: string) => void } = {}) {
    if (openTabs.value.length >= TAB_LIMIT) { showLimit(); return undefined }
    const tab = add(target, 'connecting')
    if (opts.show !== 'inline') select(tab)
    launch(tab, opts.onStarted)
    return tab.id
  }
  function openFor(target: DockTarget) {
    const key = targetKey(target)
    const tab = openTabs.value.filter((item) => targetKey(item.target) === key)
      .reduce<TermTab | undefined>((newest, item) => !newest || item.startedAt > newest.startedAt ? item : newest, undefined)
    if (tab) select(tab)
    else startNew(target)
  }
  function retry(tab: TermTab, server?: SSHServerView) {
    if (openTabs.value.length >= TAB_LIMIT) { showLimit(); return }
    stopStart(tab, !tab.sid)
    unpin(tab.sid)
    if (server && tab.target.kind === 'ssh') tab.target = { ...tab.target, server }
    tab.sid = undefined
    tab.error = undefined
    tab.endCode = undefined
    tab.suspended = false
    tab.startedAt = Date.now()
    tab.phase = 'connecting'
    select(tab)
    launch(tab)
  }
  function openSession(sid: string) {
    let tab = tabs.value.find((item) => item.sid === sid)
    if (!tab) {
      const s = fleet.sessions.find((item) => item.id === sid)
      if (!s || !visible(s)) return
      tab = add(sessionTarget(s), terminalOpen(s) ? 'live' : 'ended', Date.parse(s.startedAt))
      tab.sid = sid
      tab.endCode = s.code
      tab.suspended = !!s.suspendedAt && !s.endedAt
      received.add(sid)
      if (terminalOpen(s)) pin(tab)
    }
    select(tab)
  }
  function visible(s: Session) {
    return ownTerminal(s, account, fleet.machines.find((m) => m.id === s.machineId)?.owned)
  }
  function killCancelled(requestId: string | undefined, sid: string) {
    if (!requestId || !cancelled.has(requestId)) return false
    if (!session.killStates[sid]) kite.killSession(sid)
    return true
  }
  function reconcile() {
    const known = new Map(fleet.sessions.map((s) => [s.id, s]))
    for (const s of fleet.sessions) {
      if (!visible(s) || killCancelled(s.startRequestId, s.id)) continue
      let tab = tabs.value.find((item) => item.sid === s.id || (!!s.startRequestId && item.requestId === s.startRequestId))
      if (tab && !tab.sid) continue // The starter merges the matching snapshot and receipt.
      if (!tab && terminalOpen(s)) {
        if (session.killStates[s.id]?.phase === 'completed') continue
        tab = add(sessionTarget(s), 'live', Date.parse(s.startedAt))
        tab.sid = s.id
        pin(tab)
      }
      if (!tab) continue
      received.add(s.id)
      tab.suspended = !!s.suspendedAt && !s.endedAt
      if (terminalOpen(s)) {
        if (s.target?.name) tab.target.name = s.target.name
      } else if (s.endedAt) {
        tab.phase = 'ended'
        tab.endCode = s.code
      }
    }
    for (const tab of [...tabs.value]) {
      if (!tab.sid) continue
      const s = known.get(tab.sid)
      if ((s && !visible(s)) || (!s && received.has(tab.sid))) {
        if (!ending.has(tab.id)) removeTab(tab)
      }
    }
    for (const sid of received) if (!known.has(sid)) received.delete(sid)
  }
  colors.value = readColors()
  watch(() => fleet.sessions, reconcile, { immediate: true })

  function askEnd(tab?: TermTab) {
    if (tab) {
      if (tab.phase !== 'live') { removeTab(tab); return }
      confirmation.value = { ids: [tab.id], count: 1, tab }
      return
    }
    const open = openTabs.value
    if (open.length === 1) { askEnd(open[0]); return }
    if (open.length > 1) confirmation.value = { ids: tabs.value.map((item) => item.id), count: open.length }
  }
  function confirmEnd() {
    const request = confirmation.value
    confirmation.value = undefined
    if (request?.tab) void endTab(request.tab)
    else if (request) void endAll(request.ids)
  }

  function finishTab(tab: TermTab): Promise<boolean> {
    const pending = ending.get(tab.id)
    if (pending) return pending
    const sid = tab.sid
    if (!sid || tab.phase !== 'live' || session.killStates[sid]?.phase === 'completed') {
      removeTab(tab)
      return Promise.resolve(true)
    }
    const request = kite.killSession(sid)
    const result = new Promise<boolean>((resolve) => {
      const stop = watch(
        () => [session.killStates[sid]?.requestId, session.killStates[sid]?.phase, tab.phase] as const,
        ([id, phase, tabPhase]) => {
          if (id === request && (phase === 'sending' || phase === 'waiting') && tabPhase !== 'ended') return
          stop()
          const ok = tabPhase === 'ended' || (id === request && phase === 'completed')
          if (ok) removeTab(tab)
          resolve(ok)
        },
        { flush: 'post' },
      )
      // Mock and disconnected transports can settle synchronously.
      queueMicrotask(() => {
        const state = session.killStates[sid]
        if (state?.requestId !== request || state.phase === 'sending' || state.phase === 'waiting') return
        stop()
        if (state.phase === 'completed') removeTab(tab)
        resolve(state.phase === 'completed')
      })
    }).finally(() => ending.delete(tab.id))
    ending.set(tab.id, result)
    return result
  }
  async function endAll(ids = tabs.value.map((tab) => tab.id)) {
    const actor = account
    const selected = tabs.value.filter((tab) => ids.includes(tab.id))
    const results = await Promise.all(selected.map(finishTab))
    if (account !== actor) return
    endFailures.value = results.filter((ok) => !ok).length
    clearTimeout(failureTimer)
    failureTimer = setTimeout(() => { endFailures.value = 0 }, 4000)
  }
  const endTab = (tab: TermTab) => endAll([tab.id])
  function reset(nextAccount = auth.user?.id ?? '') {
    for (const stop of starts.values()) stop()
    starts.clear()
    received.clear()
    cancelled.clear()
    ending.clear()
    tabs.value = []
    active.value = ''
    inline.value = ''
    endFailures.value = 0
    confirmation.value = undefined
    full.value = false
    collapse()
    clearTimeout(limitTimer)
    clearTimeout(failureTimer)
    account = nextAccount
    colors.value = readColors()
  }
  onScopeDispose(() => {
    reset('')
    stopOutcome?.()
    if (typeof window !== 'undefined') window.removeEventListener('storage', syncColors)
  })
  return {
    tabs, active, open, full, inline, limitTip, endFailures, confirmation, hostKey, activeTab, openTabs, ending,
    countFor, colorOf, targetName, tabLabel, tabTitle, sessionTarget, openFor, openSession, startNew, retry,
    askEnd, confirmEnd, endTab, endAll, removeTab, collapse, reset,
  }
})
