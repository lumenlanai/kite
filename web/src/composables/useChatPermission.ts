// 对话页里「权限」的前端控制：输入框旁的盾牌、选档浮层、确认框与结果提示。
// 状态只有一份：relay 的 permissionControl，经机群快照里这个会话回到这里；本页只把选择变成请求、把状态翻成话。
//   · 有后果要确认时服务端回 needs，逐条列给用户，确认后带着同一批种类重提；后果又变了就按新的再问。
//   · 结果只用浮层说，每个请求编号只说一次；只说本页看着它排队 / 开始换的那些，打开、刷新、切换对话不补说旧的。
import { computed, ref, watch, type ComputedRef } from 'vue'
import { cancelPermissionSwitch, requestPermissionSwitch, type PermissionNeed, type PermissionWrite } from '../api/permissionSwitch'
import { interpolate, locale } from '../i18n'
import { chatPermissionMessages } from '../i18n/chatPermission'
import { useAuthStore } from '../stores/auth'
import { useFleetStore } from '../stores/fleet'
import { permissionLabel, permissionNeedText, permissionReasonText, sessionPermission, switchablePermissions } from '../util/chatPermission'
import type { SessionPermissionRequest } from '../wire/permission'
import type { Session } from '../wire/view'
import { toast, toastError, toastSuccess } from './useToast'

export interface PermissionChip {
  state: 'ready' | 'start' | 'queued' | 'applying' | 'readonly' | 'blocked'
  label: string
  prefix: string
  title: string
  clickable: boolean
}

/** 已经说过结果的请求编号：同一页里不论快照来几次、对话页挂几份，都只说一次。 */
const told = new Set<string>()

export function useChatPermission(session: ComputedRef<Session>, opts: { agentName: ComputedRef<string>; busy: ComputedRef<boolean> }) {
  const fleet = useFleetStore()
  const auth = useAuthStore()
  const w = computed(() => chatPermissionMessages[locale.value])
  const machine = computed(() => fleet.machines.find((m) => m.id === session.value.machineId))
  const control = computed(() => session.value.permissionControl)
  const now = computed(() => sessionPermission(session.value, machine.value))
  const nameOf = (mode: string) => permissionLabel(session.value, machine.value, mode)

  const popOpen = ref(false)
  const anchor = ref<HTMLElement | null>(null)
  const confirm = ref<(PermissionWrite & { needs: PermissionNeed[]; again: boolean }) | null>(null)
  const sending = ref(false)
  // 本页刚提请成功、快照还没带回来的那一份：让界面不空一拍；快照带回同一个请求后就不再用它。
  const local = ref<SessionPermissionRequest | null>(null)
  const pending = computed(() => control.value?.pending ?? (local.value && control.value?.last?.requestId !== local.value.requestId ? local.value : undefined))
  const waiting = new Set<string>()

  // 三样放在一处看：换了对话先清掉上一个的，再认新的，次序不靠监听器的先后。
  watch([() => session.value.id, () => control.value?.pending?.requestId, () => control.value?.last] as const, ([sid, id], [oldSid]) => {
    if (sid !== oldSid) {
      waiting.clear()
      local.value = null
      confirm.value = null
      popOpen.value = false
    }
    if (id) {
      waiting.add(id)
      if (local.value?.requestId === id) local.value = null
    }
    tell()
  }, { immediate: true })

  function tell() {
    const r = control.value?.last
    if (!r || !waiting.has(r.requestId) || told.has(r.requestId)) return
    told.add(r.requestId)
    if (r.state === 'applied') toastSuccess(interpolate(w.value.switched, { mode: nameOf(r.mode) }))
    else if (r.state === 'unconfirmed') toast(interpolate(w.value.unconfirmed, { mode: nameOf(control.value!.approved) }), 6000, 'warn')
    else if (r.state === 'failed') toastError(r.reason === 'switch_failed_ended' ? w.value.failedEnded : failedText(r.reason === 'switch_reverted' ? 'reverted' : 'unchanged', r.from, r.reason))
  }
  function failedText(key: 'reverted' | 'unchanged', mode: string, code: string | undefined) {
    return interpolate(w.value[key], { mode: nameOf(mode), reason: permissionReasonText(code, opts.agentName.value) }).trim()
  }

  // ── 能不能换 ──
  const owner = computed(() => machine.value?.owned !== false && !!session.value.startedBy && session.value.startedBy === auth.user?.id)
  // 换不了的原因码；空串 = 能换。available 为假 = 这个对话换了接不上。
  const blockedCode = computed(() => (!control.value || pending.value ? '' : control.value.available ? control.value.blocked ?? '' : 'resume_unsupported'))
  const options = computed(() => switchablePermissions(session.value, machine.value, now.value?.mode ?? ''))

  const chip = computed<PermissionChip | undefined>(() => {
    const cur = now.value
    if (!cur || !options.value.length || session.value.kind === 'shell') return undefined
    const p = pending.value
    const state = p ? (p.state === 'applying' ? 'applying' : 'queued') : !control.value || !owner.value ? 'readonly' : blockedCode.value ? 'blocked' : cur.atStart ? 'start' : 'ready'
    const applying = state === 'applying'
    const prefix = cur.atStart && !applying ? w.value.atStart : ''
    const label = applying ? nameOf(p!.mode) : cur.label
    const why = applying
      ? interpolate(w.value.applying, { mode: label })
      : [
          interpolate(w.value.title, { mode: prefix + label }),
          state === 'queued' ? interpolate(w.value.queued, { mode: nameOf(p!.mode) }) : '',
          control.value && !owner.value ? w.value.readonly : permissionReasonText(blockedCode.value, opts.agentName.value),
        ].filter(Boolean).join('\n')
    return { state, label, prefix, title: why, clickable: !!control.value && owner.value }
  })
  // 开着浮层时变得不可换（取消分享、换了服务端）：收起，不留一个点不动的浮层。
  watch(() => chip.value?.clickable, (ok) => { if (!ok) popOpen.value = false })

  function open(el: HTMLElement) {
    anchor.value = el
    popOpen.value = !popOpen.value
  }

  // ── 提请 / 撤销 ──
  function pick(mode: string, when: PermissionWrite['when']) {
    popOpen.value = false
    void submit({ mode, when })
  }
  async function submit(body: PermissionWrite) {
    if (sending.value) return
    sending.value = true
    const sid = session.value.id
    try {
      const r = await requestPermissionSwitch(sid, body)
      if (session.value.id !== sid) return
      if (r.ok) {
        confirm.value = null
        local.value = r.request
        waiting.add(r.request.requestId)
        tell() // 换得很快时，结果可能比这次回应先到。
        return
      }
      // 只确认界面上说得清的后果；一条都说不清就当没换成，不替用户默认同意。
      const needs = r.reason === 'acknowledgement_required' ? (r.needs ?? []).filter((n) => permissionNeedText(n, opts.agentName.value)) : []
      confirm.value = needs.length ? { mode: body.mode, when: body.when, needs, again: !!body.acknowledge } : null
      if (!needs.length) toastError(failedText('unchanged', now.value?.mode ?? '', r.reason))
    } finally {
      sending.value = false
    }
  }
  function onConfirm() {
    const c = confirm.value
    if (c) void submit({ mode: c.mode, when: c.when, acknowledge: c.needs.map((n) => n.kind) })
  }
  async function undo() {
    const p = pending.value
    if (p?.state !== 'queued') return
    popOpen.value = false
    const sid = session.value.id
    const r = await cancelPermissionSwitch(sid, p.requestId)
    if (session.value.id !== sid) return
    if (r.ok) local.value = null
    else toastError(permissionReasonText(r.reason, opts.agentName.value) || permissionReasonText('switch_in_progress', opts.agentName.value))
  }

  // ── 浮层与确认框要的内容 ──
  const pop = computed(() => ({
    open: popOpen.value,
    anchor: anchor.value,
    agent: opts.agentName.value,
    current: now.value?.mode ?? '',
    options: options.value,
    busy: opts.busy.value,
    atStart: !!now.value?.atStart,
    ownTimers: !!control.value?.ownTimers,
    locked: !!blockedCode.value || pending.value?.state === 'applying',
    blocked: permissionReasonText(blockedCode.value, opts.agentName.value),
    queued: pending.value?.state === 'queued' ? nameOf(pending.value.mode) : '',
    applying: pending.value?.state === 'applying' ? nameOf(pending.value.mode) : '',
  }))
  const dialog = computed(() => ({
    open: !!confirm.value,
    title: confirm.value ? interpolate(w.value.confirmTitle, { mode: nameOf(confirm.value.mode) }) : '',
    message: confirm.value?.again ? w.value.reasons.acknowledgement_required : '',
    lines: (confirm.value?.needs ?? []).map((n) => permissionNeedText(n, opts.agentName.value)),
    confirmLabel: w.value.confirmGo,
    cancelLabel: w.value.cancel,
    busy: sending.value,
  }))

  return { chip, pop, dialog, open, close: () => { popOpen.value = false }, pick, undo, onConfirm, onCancel: () => { confirm.value = null } }
}
