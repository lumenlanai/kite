<script setup lang="ts">
// 设备卡片上的「打开终端」。设备卡片（个人版 / 团队版成员电脑）与团队版主机卡片共用同一个按钮。
//   · 目标有两种：device（有接入程序的电脑，按机器编号）与 host（团队主机，按资产编号，没有接入程序）。
//   · 不可用时按钮变灰但仍可聚焦，悬停 / 聚焦 / 点按时贴一个气泡说原因——气泡是浮层，卡片的高度与各行位置前后不变。
//   · 判定顺序固定：离线 → 权限范围不含终端（机主与被分享者说法不同）→ 电脑本机没开终端（带「怎么开启」）。
//   · 主机目标的判定只有调用方知道（团队版按部署管理员与主机是否开了终端算），经 blocked 传入，这里只负责呈现。
//   · 点击后转圈、不可重复点；成功就进入会话，失败用顶部浮层说原因。
//   · 服务器（SSH）目标自己不起会话：点击只发出 open，由服务器列表接着走操作密码、补凭据、确认身份那一套；外观与上面一致，停用与进行中由调用方传入。
import { computed, onBeforeUnmount, ref, useId, watch } from 'vue'
import { t } from '../../i18n'
import { toast } from '../../composables/useToast'
import { useLandOnNewSession } from '../../composables/useLandOnNewSession'
import { useSessionStarter, type StartSpec } from '../../composables/useSessionStarter'
import { useFleetStore } from '../../stores/fleet'
import { shellEnableSteps } from '../../util/osCommands'
import { sharedStartText } from '../../util/startFailureShared'
import type { SessionError } from '../../wire/events'
import AnchoredPopover from '../AnchoredPopover.vue'
import ShellEnableSteps from '../ShellEnableSteps.vue'

export type ShellTarget = { kind: 'device'; machineId: string } | { kind: 'host'; serverId: string } | { kind: 'ssh' }
export type ShellBlock = 'offline' | 'hostAdminOnly' | 'hostNotEnabled'

const props = defineProps<{
  target: ShellTarget
  /** 主机目标不可用的原因（调用方按部署管理员与主机是否开了终端算）；空 = 可点。设备目标不看它。 */
  blocked?: ShellBlock | ''
  /** 服务器目标：这台服务器不能开终端（已停用）。只变灰，不出气泡。 */
  disabled?: boolean
  /** 服务器目标：正在为这台服务器开终端（转圈）。 */
  working?: boolean
}>()
const emit = defineEmits<{ started: [sessionId: string]; open: [] }>()

const fleet = useFleetStore()
const land = useLandOnNewSession()
const machine = computed(() => (props.target.kind === 'device' ? fleet.machines.find((m) => m.id === (props.target as { machineId: string }).machineId) : undefined))

type Reason = '' | 'offline' | 'ownerNotAllowed' | 'sharedNotAllowed' | 'notEnabled' | 'hostAdminOnly' | 'hostNotEnabled'
const reason = computed<Reason>(() => {
  if (props.target.kind === 'ssh') return ''
  if (props.target.kind === 'host') return props.blocked ?? ''
  const m = machine.value
  if (!m || !m.online) return 'offline'
  if (m.shellAllowed === false) return m.owned === false ? 'sharedNotAllowed' : 'ownerNotAllowed'
  // shellEnabled 为空（旧接入程序没上报）按可点，服务端 shell_disabled 兜底。
  if (m.shellEnabled === false) return 'notEnabled'
  return ''
})
const reasonText = computed(() => (reason.value ? t(`shellEntry.${reason.value}`) : ''))
const steps = computed(() => shellEnableSteps(machine.value?.os))

// ── 气泡 ──
const btn = ref<HTMLElement | null>(null)
const tip = ref(false)
const showSteps = ref(false)
const tipId = useId()
let hideTimer: ReturnType<typeof setTimeout> | undefined
function showTip() {
  clearTimeout(hideTimer)
  if (reason.value) tip.value = true
}
function hideSoon() {
  clearTimeout(hideTimer)
  hideTimer = setTimeout(() => {
    tip.value = false
    showSteps.value = false
  }, 160)
}
function closeTip() {
  tip.value = false
  showSteps.value = false
}
watch(reason, (r) => { if (!r) closeTip() })

// ── 起会话 ──
function failureText(outcome: SessionError): string {
  const host = props.target.kind === 'host'
  switch (outcome.code) {
    case 'machine_offline': return t('shellEntry.offline')
    case 'shell_not_granted': return host ? t('shellEntry.hostAdminOnly') : t(machine.value?.owned === false ? 'shellEntry.sharedNotAllowed' : 'shellEntry.ownerNotAllowed')
    case 'shell_disabled': return host ? t('shellEntry.hostNotEnabled') : t('shellEntry.notEnabled')
  }
  return sharedStartText(outcome.code)
}
const starter = useSessionStarter({
  onStarted: (sessionId) => {
    emit('started', sessionId)
    void land(sessionId)
  },
  failureText: (outcome) => failureText(outcome),
})
const busy = computed(() => (props.target.kind === 'ssh' ? !!props.working : starter.busy.value))
const off = computed(() => !!reason.value || (props.target.kind === 'ssh' && !!props.disabled))
// 失败只用顶部浮层说，按钮与卡片不变。
watch(() => starter.error.value, (message) => { if (message) toast(message, 6000, 'error') })

function open() {
  if (busy.value) return
  if (props.target.kind === 'ssh') {
    if (!props.disabled) emit('open')
    return
  }
  if (reason.value) {
    if (tip.value) closeTip()
    else showTip()
    return
  }
  const spec: StartSpec = props.target.kind === 'host'
    ? { machineId: '', serverId: props.target.serverId, workspace: '', shell: true }
    : { machineId: props.target.machineId, workspace: '', shell: true }
  void starter.start(spec)
}
onBeforeUnmount(() => clearTimeout(hideTimer))
</script>

<template>
  <span class="osb-wrap" @click.stop @keydown.enter.stop @keydown.space.stop @contextmenu.stop>
    <button
      ref="btn" type="button" class="osb" :class="{ off, busy }" data-testid="open-shell"
      :aria-label="t('shellEntry.open')" :aria-disabled="off ? 'true' : undefined" :aria-busy="busy || undefined" :aria-describedby="reason ? tipId : undefined"
      :data-reason="reason || undefined"
      @click="open" @mouseenter="showTip" @mouseleave="hideSoon" @focus="showTip" @blur="hideSoon"
    >
      <i v-if="busy" class="osb-spin" aria-hidden="true"></i>
      <i v-else class="wb-ico osb-ico" style="--src: url(/icons/wb/terminal.svg)" aria-hidden="true"></i>
      <span class="osb-t">{{ t('shellEntry.open') }}</span>
    </button>
    <AnchoredPopover
      :open="tip && !!reason" :anchor="btn" placement="bottom-end" role="tooltip" :width="280" :restore-focus="false" initial-focus="none"
      :label="t('shellEntry.open')" testid="open-shell-tip" @close="closeTip"
    >
      <div :id="tipId" class="osb-tip" @mouseenter="showTip" @mouseleave="hideSoon" @focusin="showTip">
        <p class="osb-tip-t" data-testid="open-shell-reason">{{ reasonText }}</p>
        <template v-if="reason === 'notEnabled'">
          <button type="button" class="osb-how" data-testid="open-shell-how" :aria-expanded="showSteps" @click="showSteps = !showSteps">{{ showSteps ? '▾ ' : '▸ ' }}{{ t('shellEntry.howTo') }}</button>
          <ShellEnableSteps v-if="showSteps" :steps="steps" />
        </template>
      </div>
    </AnchoredPopover>
  </span>
</template>

<style scoped>
.osb-wrap { display: inline-flex; flex: none; margin-left: auto; }
.osb {
  display: inline-flex; align-items: center; justify-content: center; gap: 5px; height: 28px; padding: 0 10px; border: 1px solid var(--line); border-radius: 8px;
  background: var(--paper); color: var(--ink-2); font: inherit; font-size: 12px; line-height: 1; white-space: nowrap; cursor: pointer;
}
.osb:hover:not(.off), .osb:focus-visible { border-color: var(--azure); color: var(--azure); }
.osb.off { opacity: .5; cursor: not-allowed; }
.osb.busy { cursor: progress; }
.osb-ico { width: 14px; height: 14px; }
.osb-spin { width: 13px; height: 13px; border: 2px solid var(--line); border-top-color: var(--azure); border-radius: 50%; animation: osb-turn .8s linear infinite; }
@keyframes osb-turn { to { transform: rotate(360deg); } }
@media (prefers-reduced-motion: reduce) { .osb-spin { animation-duration: 2.4s; } }
/* 窄屏只留图标；aria-label 仍是同一句文字。 */
@media (max-width: 479px) {
  .osb { width: 32px; padding: 0; }
  .osb-t { display: none; }
}
.osb-tip { display: flex; flex-direction: column; gap: 6px; padding: 9px 11px; font-size: 12.5px; line-height: 1.55; color: var(--ink-2); overflow-wrap: anywhere; }
.osb-tip-t { margin: 0; }
.osb-how { align-self: flex-start; padding: 0; border: 0; background: none; font: inherit; font-size: 12.5px; color: var(--azure-strong); cursor: pointer; }
</style>
