<script setup lang="ts">
// 设备卡片上的「打开终端」。设备卡片（个人版 / 团队版成员电脑）与团队版主机卡片共用同一个按钮。
//   · 目标有两种：device（有接入程序的电脑，按机器编号）与 host（团队主机，按资产编号，没有接入程序）。
//   · 不可用时按钮变灰但仍可聚焦，悬停 / 聚焦 / 点按时贴一个气泡说原因——气泡是浮层，卡片的高度与各行位置前后不变。
//   · 判定顺序固定：离线 → 被分享者（终端只有机主能开）→ 这台电脑的终端不可用（本机关掉 / 云鸢需要更新，两种说法）。机主本人开终端不看智能体授权。
//   · 主机目标的判定只有调用方知道（团队版按部署管理员与主机是否开了终端算），经 blocked 传入，这里只负责呈现。
//   · 服务器按钮把点击交回列表，由列表判断是否要先填凭据。
import { computed, onBeforeUnmount, ref, useId, watch } from 'vue'
import { t } from '../../i18n'
import { useFleetStore } from '../../stores/fleet'
import { sessionCountText, useTerminalDockStore, type DockTarget } from '../../stores/terminalDock'
import AnchoredPopover from '../AnchoredPopover.vue'

export type ShellTarget = DockTarget
export type ShellBlock = 'offline' | 'hostAdminOnly' | 'hostNotEnabled'

const props = defineProps<{
  target: ShellTarget
  /** 主机目标不可用的原因（调用方按部署管理员与主机是否开了终端算）；空 = 可点。设备目标不看它。 */
  blocked?: ShellBlock | ''
  /** 服务器目标：这台服务器不能开终端（已停用）。只变灰，不出气泡。 */
  disabled?: boolean
}>()
const emit = defineEmits<{ open: [] }>()

const fleet = useFleetStore()
const dock = useTerminalDockStore()
const count = computed(() => dock.countFor(props.target))
const machine = computed(() => (props.target.kind === 'device' ? fleet.machines.find((m) => m.id === (props.target as { machineId: string }).machineId) : undefined))

type Reason = '' | 'offline' | 'sharedNotAllowed' | 'localOff' | 'needsUpdate' | 'hostAdminOnly' | 'hostNotEnabled'
const reason = computed<Reason>(() => {
  if (props.target.kind === 'ssh') return ''
  if (props.target.kind === 'host') return props.blocked ?? ''
  const m = machine.value
  if (!m || !m.online) return 'offline'
  if (m.owned === false) return 'sharedNotAllowed'
  // shellEnabled 为空（旧接入程序没上报）按可点，服务端 shell_disabled 兜底。
  if (m.shellEnabled === false) return m.shellOffReason === 'update_required' ? 'needsUpdate' : 'localOff'
  return ''
})
const reasonText = computed(() => (reason.value ? t(`shellEntry.${reason.value}`) : ''))

// ── 气泡 ──
const btn = ref<HTMLElement | null>(null)
const tip = ref(false)
const tipId = useId()
let hideTimer: ReturnType<typeof setTimeout> | undefined
function showTip() {
  clearTimeout(hideTimer)
  if (reason.value) tip.value = true
}
function hideSoon() {
  clearTimeout(hideTimer)
  hideTimer = setTimeout(() => { tip.value = false }, 160)
}
function closeTip() {
  tip.value = false
}
watch(reason, (r) => { if (!r) closeTip() })

const off = computed(() => !!reason.value || !!props.disabled)
function open() {
  if (props.disabled) return
  if (reason.value) {
    if (tip.value) closeTip()
    else showTip()
    return
  }
  if (props.target.kind === 'ssh') emit('open')
  else dock.openFor(props.target)
}
onBeforeUnmount(() => clearTimeout(hideTimer))
</script>

<template>
  <span class="osb-wrap" @click.stop @keydown.enter.stop @keydown.space.stop @contextmenu.stop>
    <button
      ref="btn" type="button" class="osb" :class="{ off }" data-testid="open-shell"
      :aria-label="count ? t('terminal.entryCount', { count: sessionCountText(count) }) : t('shellEntry.open')" :aria-disabled="off ? 'true' : undefined" :aria-describedby="reason ? tipId : undefined"
      :data-reason="reason || undefined"
      @click="open" @mouseenter="showTip" @mouseleave="hideSoon" @focus="showTip" @blur="hideSoon"
    >
      <i class="wb-ico osb-ico" style="--src: url(/icons/wb/terminal.svg)" aria-hidden="true"></i>
      <span class="osb-t">{{ t('shellEntry.open') }}</span>
      <span v-if="count" class="osb-count" aria-hidden="true">{{ count }}</span>
    </button>
    <AnchoredPopover
      :open="tip && !!reason" :anchor="btn" placement="bottom-end" role="tooltip" :width="280" :restore-focus="false" initial-focus="none"
      :label="t('shellEntry.open')" testid="open-shell-tip" @close="closeTip"
    >
      <div :id="tipId" class="osb-tip" @mouseenter="showTip" @mouseleave="hideSoon" @focusin="showTip">
        <p class="osb-tip-t" data-testid="open-shell-reason">{{ reasonText }}</p>
      </div>
    </AnchoredPopover>
  </span>
</template>

<style scoped>
.osb-wrap { display: inline-flex; flex: none; margin-left: auto; }
.osb {
  position: relative; display: inline-flex; align-items: center; justify-content: center; gap: 5px; height: 28px; padding: 0 10px; border: 1px solid var(--line); border-radius: 8px;
  background: var(--paper); color: var(--ink-2); font: inherit; font-size: 12px; line-height: 1; white-space: nowrap; cursor: pointer;
}
.osb:hover:not(.off), .osb:focus-visible { border-color: var(--azure); color: var(--azure); }
.osb.off { opacity: .5; cursor: not-allowed; }
.osb-count { position: absolute; top: -6px; right: -6px; display: grid; place-items: center; min-width: 15px; height: 15px; padding: 0 3px; border-radius: 8px; background: var(--teal-wash); color: var(--teal-ink); font-size: 10px; font-weight: 650; }
.osb-ico { width: 14px; height: 14px; }
/* 窄屏只留图标；aria-label 仍是同一句文字。 */
@media (max-width: 479px) {
  .osb { width: 32px; padding: 0; }
  .osb-t { display: none; }
}
.osb-tip { display: flex; flex-direction: column; gap: 6px; padding: 9px 11px; font-size: 12.5px; line-height: 1.55; color: var(--ink-2); overflow-wrap: anywhere; }
.osb-tip-t { margin: 0; }
</style>
