<script setup lang="ts">
// 对话页的会话舞台（S2-L2，从旧会话页中间区整体抽出）：一个会话在对话页里要有的全部「中间区」能力——
// 终端、已结束时的恢复 / 归档、挂起提示、起会话失败的横幅与下一步指引、关闭会话 / 删除（二次确认）、
// 接入其他机（含接管控制条与画中画）、网页上显示不了的会话的只读说明。
// 页头（谁、在哪台电脑、为了什么）与右栏由对话页自己放，这里不重复。
import { computed, nextTick, onUnmounted, ref, watch } from 'vue'
import { storeToRefs } from 'pinia'
import { useAgentFactsStore } from '../stores/agentFacts'
import { useSessionStore } from '../stores/session'
import { useAttachStore } from '../stores/attach'
import { useUsageGate } from '@lumenlanai/kite-web/hooks'
import { useAgentKeyStore } from '../stores/agentKey'
import { kite } from '../api/ws'
import { useSessionActions } from '../composables/useSessionActions'
import { useSessionLifecycle } from '../composables/useSessionLifecycle'
import { useUnappliedToast } from '../composables/useUnappliedToast'
import { sessionDeleteCopy } from '../util/sessionDelete'
import type { Session } from '../wire/view'
import TerminalView from './TerminalView.vue'
import TermInputRecovery from './TermInputRecovery.vue'
import DeliveryNotice from './conv/DeliveryNotice.vue'
import LoginHelpDialog from './LoginHelpDialog.vue'
import AttachPip from './AttachPip.vue'
import PopupMenu, { type PopupMenuItem } from './PopupMenu.vue'
import HeadBarButton from './HeadBarButton.vue'
import { useHeadBarCompact } from '../composables/useHeadBarCompact'
import { interpolate, locale, t } from '../i18n'
import { uiModeMessages } from '../i18n/uiMode'
import { useModeSwitch } from '../composables/useModeSwitch'
import { useUiModeStore } from '../stores/uiMode'
import { useAgentKeyWords } from '../composables/useAgentKeyWords'
import { keyFillOf } from './agentKey/keyFill'
import { startFailureOf } from './agentKey/agentKeyRows'

// barTarget：对话页把操作条并进会话行（页头）里，终端上方不再单占一行；不给就还在舞台顶上（旧会话页）。
// chatSwitch：这个会话此刻答得上对话流（chatMountable），极客模式的页头才给「换成对话模式」。
const props = defineProps<{ session: Session; barTarget?: HTMLElement | null; chatSwitch?: boolean }>()

const sessionStore = useSessionStore()
const attachStore = useAttachStore()
const ent = useUsageGate()
const agentKeyStore = useAgentKeyStore()
const actions = useSessionActions()
const { globalError, errorCode, errorRetryAfterSeconds } = storeToRefs(sessionStore)

const current = computed(() => props.session)
const sid = computed(() => current.value.id)
const { running, suspended, isTUI, resumeContextNote } = useSessionLifecycle(current)
const agentFacts = useAgentFactsStore()
// 起会话时没生效的设置（权限设置、思考深度等）：终端对话也在角落弹一次浮层，与对话模式同一处实现。
useUnappliedToast(() => sid.value)

// 点开 / 切换会话时按需拉历史（relay 重启 / 超长会话本地记录为空时补上）。
watch(sid, (id) => { if (id) kite.requestHistory(id) }, { immediate: true })

// ── 起会话失败横幅 ──
const nextAction = computed(() => errorCode.value ? ent.nextStep?.(errorCode.value) : '')
// 额度恢复后，之前「流量用尽」拦下来的横幅自己收掉。
watch(
  () => ent.trafficBlocked,
  (blocked) => {
    if (!blocked && ent.clearAfterRefresh?.(errorCode.value)) sessionStore.dismissError()
  },
)
// DeepSeek 起会话缺密钥：下一步和对话页的回合提示同一套判据（keyFillOf，读这台电脑 deepseek 那一行的能力）——
// 没有绑定：能填就给「填写密钥」；已有绑定（只是这次取不到）：等重试，能更换就给「更换」；
// 云鸢里填不了：只说去这台电脑上的 DeepSeek 设置里；没拿到能力信息：什么按钮都不给。
const keyWords = useAgentKeyWords(() => current.value.agent)
const showKeyCta = computed(() => errorCode.value === 'dsh_key_unavailable')
const keyRow = computed(() => agentFacts.bySession(current.value).row)
const keyFill = computed(() => keyFillOf(keyRow.value?.keySupport?.agentKey, current.value.agent))
const keyBanner = computed(() => {
  const w = keyWords.value.sessionStart
  const f = keyFill.value
  const next = f.action === 'setup' ? w.next : f.action === 'replace' ? w.nextReplace : f.blocked ? (f.bound ? w.nextBoundBlocked : w.nextBlocked) : w.nextCheck
  return { summary: f.bound ? w.summaryBound : w.summary, next, action: f.action }
})
// DeepSeek 单次启动失败（太频繁 / 暂时取不到密钥 / 暂时不能开）：一句话，不改变密钥状态，也不给按钮。
const startFailure = computed(() => {
  const f = startFailureOf(errorCode.value, errorRetryAfterSeconds.value)
  if (!f) return ''
  const w = keyWords.value.startFail
  return f.text === 'rateLimited' ? interpolate(w.rateLimited, { n: f.n }) : w[f.text]
})
function onKeyCta() {
  const action = keyFill.value.action
  if (action) agentKeyStore.handle(action, { agent: current.value.agent, machineId: current.value.machineId, support: keyRow.value?.keySupport })
}
function onRecoveryAction() {
  sessionStore.dismissError()
  ent.resolveBlock?.()
}
const guidanceLines = computed<string[]>(() => {
  switch (errorCode.value) {
    case 'agent_not_logged_in':
      return [t('session.errGuide.notLoggedIn.login'), t('session.errGuide.notLoggedIn.apiKey')]
    case 'no_bin':
    case 'pty_spawn_failed':
      return [t('session.errGuide.noBin.install'), t('session.errGuide.noBin.path')]
    default:
      return []
  }
})
const showLoginHelp = ref(false)
// 横幅压住终端右下角浮控的问题：用实测高度把浮控上移，两者不重叠。
const errBanner = ref<HTMLElement | null>(null)
const errInset = ref(0)
let errObserver: ResizeObserver | null = null
const ERR_BANNER_GAP = 18 + 8
function measureErrBanner() {
  const el = errBanner.value
  errInset.value = el ? el.offsetHeight + ERR_BANNER_GAP : 0
}
watch(globalError, async () => {
  await nextTick()
  errObserver?.disconnect()
  measureErrBanner()
  if (errBanner.value && typeof ResizeObserver !== 'undefined') {
    errObserver = new ResizeObserver(measureErrBanner)
    errObserver.observe(errBanner.value)
  }
})
onUnmounted(() => {
  errObserver?.disconnect()
  errObserver = null
})

// ── 接管控制条 ──
const mirrorAttach = computed(() => attachStore.mirrorAttachOf(sid.value))
const mirrorReadonly = computed(() => !!mirrorAttach.value && mirrorAttach.value.inputOwner !== 'user')
async function mirrorToggleControl() {
  const att = mirrorAttach.value
  if (!att) return
  if (att.inputOwner === 'user') await attachStore.handback(att.id)
  else await attachStore.takeover(att.id)
}

// ── 操作条并进会话行：行内放不下时，停止收进「更多」（判据与对话模式的页头共用 useHeadBarCompact） ──
const docked = computed(() => !!props.barTarget)
const compact = useHeadBarCompact(computed(() => props.barTarget))
const moreOpen = ref(false)
const moreBtn = ref<{ $el: HTMLElement } | null>(null)
const moreAnchor = computed(() => moreBtn.value?.$el ?? null)
const moreItems = computed<PopupMenuItem[]>(() => {
  const list: PopupMenuItem[] = []
  if (showToChat.value) list.push({ label: toChatLabel.value, testid: 'stage-to-chat', disabled: modeSwitch.state.value === 'saving', onClick: toChat })
  if (running.value) {
    if (!isTUI.value) list.push({ label: t('session.stop'), testid: 'session-stop-action', onClick: stopCurrent })
  }
  return list
})

// ── 换成对话模式：与对话页、设置页同一个切换函数；成功后这一页自己被对话页替换，失败留一句话并把焦点还给终端 ──
const modeSwitch = useModeSwitch()
const uiMode = useUiModeStore()
// 显示条件：这个会话答得上对话流、此刻是极客模式、会话在跑。
const showToChat = computed(() => !!props.chatSwitch && uiMode.mode === 'geek' && running.value)
const toChatLabel = computed(() => {
  const w = uiModeMessages[locale.value]
  return interpolate(w.switchTo, { mode: w.easyName })
})
const modeNoteClosed = ref(false)
const modeNote = computed(() => (!modeNoteClosed.value && (modeSwitch.state.value === 'failed' || modeSwitch.state.value === 'conflict') ? modeSwitch.note.value : ''))
async function toChat() {
  modeNoteClosed.value = false
  const ok = await modeSwitch.switchTo('easy')
  if (!ok) void nextTick(() => singleTerm.value?.focus?.())
}

// ── 单视图终端重新贴合 ──
const singleTerm = ref<{ refit?: () => void; focus?: () => void } | null>(null)
watch(sid, () => {
  void nextTick(() => singleTerm.value?.refit?.())
})

// ── 停止 / 删除 ──
function stopCurrent() {
  kite.sendStop(sid.value)
}
// 删除 / 归档已结束会话：claude 系呈现「归档」，其余呈现「移除」。弹窗文案在打开时冻结，避免在途时按钮闪色。
const delCopy = computed(() => sessionDeleteCopy(current.value))
const confirmDelete = ref(false)
const deleteErr = ref('')
const deleting = ref(false)
const frozenDelCopy = ref(sessionDeleteCopy(null))
let deleteTarget: Session | null = null
function askDelete() {
  deleteTarget = current.value
  frozenDelCopy.value = sessionDeleteCopy(deleteTarget)
  deleteErr.value = ''
  confirmDelete.value = true
}
async function doDelete() {
  if (!deleteTarget || deleting.value) return
  deleting.value = true
  try {
    await actions.remove(deleteTarget)
    confirmDelete.value = false
  } catch (e) {
    deleteErr.value = (e as Error).message || t('session.deleteFailed')
  } finally {
    deleting.value = false
  }
}
defineExpose({ refit: () => singleTerm.value?.refit?.() })
</script>

<template>
  <div class="stage" data-testid="session-stage" :style="{ '--term-bottom-inset': errInset + 'px' }">
    <!-- 接管观察画中画：跨机观察浮层不绑定当前会话形态，发起会话已结束 / 非交互时也在。 -->
    <AttachPip />

    <!-- 会话操作条：停止 / 关闭（在跑）、挂起与已结束的标记与删除。
         对话页里它并进会话行（Teleport 到页头）；行内放不下就收进「更多」。 -->
    <Teleport :to="barTarget || 'body'" :disabled="!barTarget">
    <div class="stage-bar" :class="{ docked }" data-testid="stage-bar">
      <HeadBarButton
        v-if="showToChat && !(docked && compact)"
        :docked="docked"
        :disabled="modeSwitch.state.value === 'saving'"
        data-testid="stage-to-chat"
        @click="toChat"
      >{{ modeSwitch.state.value === 'saving' ? uiModeMessages[locale].saving : toChatLabel }}</HeadBarButton>
      <template v-if="docked && compact && moreItems.length">
        <HeadBarButton
          ref="moreBtn"
          class="more-btn"
          docked
          :aria-expanded="moreOpen"
          aria-haspopup="menu"
          data-testid="stage-more"
          @click="moreOpen = !moreOpen"
        >
          {{ t('session.moreActions') }}
          <i class="wb-ico more-caret" style="--src: url(/icons/wb/chevron-down.svg)" aria-hidden="true"></i>
        </HeadBarButton>
        <PopupMenu :open="moreOpen" :anchor="moreAnchor" :items="moreItems" :label="t('session.moreActions')" testid="stage-more-menu" @close="moreOpen = false" />
      </template>
      <template v-if="running">
        <div v-if="!(docked && compact) && !isTUI" class="head-actions">
          <button class="stop" :title="t('session.stopTitle')" data-testid="session-stop-action" @click="stopCurrent">{{ t('session.stop') }}</button>
        </div>
      </template>
      <span v-else-if="suspended" class="suspended-flag" data-testid="session-suspended-flag">
        {{ current.task?.tidy === 'offline' ? t('tasks.end.waitingOnline') : t('session.suspendedFlag') }}
        <button class="del" :title="t(delCopy.actionKey)" data-testid="session-delete-action" @click="askDelete">{{ t(delCopy.actionKey) }}</button>
      </span>
    </div>
    </Teleport>

    <!-- 已结束的对话不在这里画：一律进只读记录视图（CompanionTaskPanel / HistoryRecordView）。 -->
    <!-- 交互会话：整块铺满一个终端，输入由终端原生承接。 -->
    <template v-if="isTUI">
      <div v-if="suspended" class="suspend-banner" data-testid="session-suspend-banner">
        <span class="spin"></span>
        <span>{{ current.task?.tidy === 'offline' ? t('tasks.end.waitingOnline') : t('session.suspended') }}</span>
        <span v-if="resumeContextNote" class="note">{{ t('session.resumeContextNote', { agent: agentFacts.bySession(current).display }) }}</span>
      </div>
      <div v-if="mirrorAttach" class="mirror-bar" data-testid="mirror-bar">
        <span class="mb-dot"></span>
        <span class="mb-txt">{{ mirrorReadonly ? t('attach.main.watching') : t('attach.main.driving') }}</span>
        <button type="button" class="mb-btn" data-testid="mirror-toggle" @click="mirrorToggleControl">
          {{ mirrorReadonly ? t('attach.pip.takeover') : t('attach.pip.handback') }}
        </button>
        <button type="button" class="mb-btn" data-testid="mirror-detach" @click="attachStore.detach(mirrorAttach.id)">
          {{ t('attach.pip.detach') }}
        </button>
      </div>
      <p v-if="modeNote" class="stage-mode-note" role="status" data-testid="stage-mode-note">
        <span>{{ modeNote }}</span>
        <button type="button" class="stage-mode-note-x" :aria-label="t('common.close')" :title="t('common.close')" data-testid="stage-mode-note-close" @click="modeNoteClosed = true">×</button>
      </p>
      <TermInputRecovery :session-id="sid" />
      <!-- 等你发出的消息（另一台设备或智能体排进来的）：和对话视图同一个提示条，终端里也看得到、取消得掉。 -->
      <DeliveryNotice :session-id="sid" />
      <div class="term-workspace stage-term">
        <TerminalView ref="singleTerm" :key="sid" :session-id="sid" :follow="mirrorReadonly" />
        <div v-if="mirrorReadonly" class="mirror-guard" :title="t('attach.pip.footAgent')" data-testid="mirror-guard"></div>
      </div>
    </template>
    <!-- 网页上显示不了的会话（没有终端画面）：只给一句说明，不给输入框。 -->
    <template v-else>
      <div class="stage-foot">
        <div v-if="suspended" class="readonly-bar suspended-bar" data-testid="session-suspended-bar">{{ current.task?.tidy === 'offline' ? t('tasks.end.waitingOnline') : t('session.suspended') }}</div>
        <div v-else class="readonly-bar" data-testid="session-unviewable">{{ t('session.unviewable') }}</div>
      </div>
    </template>

    <!-- 起会话失败的全局错误横幅：按错误码给「下一步怎么办」；未识别的回落纯文案。 -->
    <div v-if="globalError" ref="errBanner" class="startup-error" data-testid="startup-error">
      <span class="x">!</span>
      <div class="body">
        <template v-if="errorCode === 'agent_not_logged_in'">
          <span class="msg">{{ t('session.notLoggedIn.summary') }}</span>
          <button class="guide-detail" @click="showLoginHelp = true">{{ t('session.notLoggedIn.viewDetail') }}</button>
        </template>
        <template v-else-if="startFailure">
          <span class="msg" data-testid="startup-key-failure">{{ startFailure }}</span>
        </template>
        <template v-else-if="showKeyCta">
          <span class="msg">{{ keyBanner.summary }}</span>
          <ul class="guide"><li>{{ keyBanner.next }}</li></ul>
          <button v-if="keyBanner.action" class="recovery-cta" data-testid="startup-key-cta" @click="onKeyCta">{{ keyWords.act[keyBanner.action] }}</button>
        </template>
        <template v-else>
          <span class="msg">{{ globalError }}</span>
          <ul v-if="guidanceLines.length" class="guide">
            <li v-for="(line, i) in guidanceLines" :key="i">{{ line }}</li>
          </ul>
          <button v-if="nextAction" class="recovery-cta" @click="onRecoveryAction">{{ nextAction }}</button>
        </template>
      </div>
      <button class="dismiss" :title="t('common.close')" @click="sessionStore.dismissError()">×</button>
    </div>

    <Teleport to="body">
      <LoginHelpDialog :open="showLoginHelp" :message="globalError" @close="showLoginHelp = false" />
    </Teleport>

    <!-- 删除 / 归档会话二次确认：删历史不可逆（审计流水保留）。挂到 body：会话页骨架 .conv-body 是尺寸容器，
         fixed 遮罩留在里面会按它定位、被关在对话区里。 -->
    <Teleport to="body">
    <div v-if="confirmDelete" class="confirm-mask" data-testid="session-delete-confirm" @click.self="confirmDelete = false">
      <div class="confirm-box">
        <div class="ttl">{{ t(frozenDelCopy.titleKey) }}</div>
        <div class="desc">{{ t(frozenDelCopy.descKey) }}</div>
        <div v-if="deleteErr" class="rename-err">{{ deleteErr }}</div>
        <div class="acts">
          <button class="btn ghost" @click="confirmDelete = false">{{ t('common.cancel') }}</button>
          <button class="btn" :class="frozenDelCopy.archivable ? 'primary' : 'danger'" :disabled="deleting" data-testid="session-delete-ok" @click="doDelete">{{ t(frozenDelCopy.okKey) }}</button>
        </div>
      </div>
    </div>
    </Teleport>
  </div>
</template>

<style scoped>
.stage { position: relative; display: flex; flex-direction: column; flex: 1 1 auto; min-width: 0; min-height: 0; overflow: hidden; }
.stage-bar { display: flex; flex: none; align-items: center; justify-content: flex-end; flex-wrap: wrap; gap: 8px; padding: 6px 12px 0; }
/* 并进会话行之后不再单占一行：没有自己的内边距，跟页头的按钮同一行同一个间距，放不下由「更多」兜。 */
.stage-bar.docked { padding: 0; flex-wrap: nowrap; gap: 6px; }
.stage-mode-note { display: flex; align-items: center; gap: 8px; margin: 0; padding: 6px 14px 0; font-size: 12.5px; color: var(--ink-2); }
.stage-mode-note > span { flex: 1 1 auto; min-width: 0; text-wrap: pretty; line-break: strict; }
.stage-mode-note > span::before { content: ""; display: inline-block; width: 7px; height: 7px; margin-right: 7px; border-radius: 50%; background: var(--gold); vertical-align: 1px; }
.stage-mode-note-x { flex: none; width: 22px; height: 22px; border: 0; border-radius: 6px; background: none; color: var(--ink-faint); font-size: 16px; line-height: 1; cursor: pointer; }
.stage-mode-note-x:hover { background: var(--paper-3); color: var(--ink); }
.stage-mode-note-x:focus-visible { outline: 2px solid var(--azure); outline-offset: 1px; }
.more-btn { gap: 4px; }
.more-caret { width: 12px; height: 12px; }
.stage-term { position: relative; flex: 1; min-height: 0; padding: 8px 12px 12px; display: flex; flex-direction: column; }
.stage-foot { flex: none; padding: 12px; }
.rename-err { margin-top: 8px; font-size: 12.5px; color: var(--verm-ink, var(--vermilion)); }
/* [#bg] 背景图作用域 = 整个 TUI 正文工作区：一张图铺满此层（栅格/单终端皆在其内），
   终端格透明浮其上（--term-cell-bg: transparent），取代旧「每格各画一张」的割裂观感。
   遮罩（--term-bg-overlay）按可见度叠在图上保文字可读。无背景图时此层无背景（image=none、
   overlay=transparent），回落各格纯色，行为同旧版。CSS 变量由 termPrefs.applyVars 写入 :root。 */
.term-workspace {
  background-image: linear-gradient(var(--term-bg-overlay, transparent), var(--term-bg-overlay, transparent)),
    var(--term-bg-image, none);
  background-size: cover;
  background-position: center;
  background-repeat: no-repeat;
  border-radius: 10px;
}
/* 竖屏多榨几列：桌面 .term-workspace 内联 padding:8px 28px 20px（左右各 28px @375px
   浪费 ~7 列）→ 窄屏收窄横向内边距。窄屏整体交给手机应用，此处覆盖兜舞台在窄视口被直接渲染的边角场景，不破桌面。 */
@media (max-width: 680px) {
  .term-workspace {
    padding: 6px 8px 10px;
  }
}
/* 会话头操作区：stop（停当前回答）。 */
.head-actions {
  display: inline-flex;
  gap: 8px;
}
.head-actions .stop {
  font-size: 12.5px;
  color: var(--ink-2);
  background: var(--paper-2);
  border: 1px solid var(--line);
  border-radius: 7px;
  padding: 5px 11px;
  cursor: pointer;
  font-family: inherit;
}
.head-actions .stop:hover {
  color: var(--azure);
  border-color: var(--azure-soft);
}
/* 归档/移除按钮。 */
.suspended-flag .del {
  font-size: 12px;
  color: var(--ink-2);
  background: var(--paper-2);
  border: 1px solid var(--line);
  border-radius: 7px;
  padding: 4px 10px;
  cursor: pointer;
  font-family: inherit;
}
.suspended-flag .del:hover {
  color: var(--vermilion);
  border-color: var(--vermilion);
}
/* 挂起·可重连（[修 #13]）：离线但未真结束——金色「离线·重连中」（别于 vermilion 报错 / ink-faint 已结束）。
   内嵌归档/移除按钮：主动关闭/归档不受重连态阻塞。 */
.suspended-flag {
  font-size: 12px;
  color: var(--gold-ink);
  display: inline-flex;
  align-items: center;
  gap: 6px;
  white-space: nowrap;
}
/* 被控镜像接管控制条：主视图显示镜像会话时的只读/接手态 + 控制动作。
   右侧给 PiP 浮层（宽 min(340px,46vw)，挂 .main 右上）让位——否则接手/断开按钮被 PiP 盖住点不到。 */
.mirror-bar {
  margin: 8px calc(min(340px, 46vw) + 40px) 0 28px;
  padding: 6px 12px;
  border-radius: 8px;
  background: var(--azure-ghost);
  color: var(--ink);
  font-size: 12.5px;
  display: flex;
  align-items: center;
  gap: 10px;
  flex-wrap: wrap;
}
.mirror-bar .mb-dot {
  width: 7px;
  height: 7px;
  border-radius: 999px;
  background: var(--azure);
  flex: none;
}
.mirror-bar .mb-txt {
  flex: 1;
  min-width: 0;
}
.mirror-bar .mb-btn {
  border: 1px solid var(--line);
  background: var(--paper);
  color: var(--ink);
  border-radius: 6px;
  padding: 2px 10px;
  font-size: 12px;
  cursor: pointer;
}
.mirror-bar .mb-btn:hover {
  border-color: var(--azure-soft);
}
/* 只读遮罩（[E1]）：只覆盖终端区（term-workspace 内 absolute），可见不可插手。 */
.mirror-guard {
  position: absolute;
  inset: 8px 28px 20px;
  cursor: not-allowed;
  background: transparent;
  z-index: 5;
}
.suspend-banner {
  margin: 8px 28px 0;
  padding: 8px 12px;
  border-radius: 8px;
  background: var(--gold-wash);
  color: var(--gold-ink);
  font-size: 13px;
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
}
.suspend-banner .note {
  color: var(--ink-faint);
  font-size: 12px;
}
.suspend-banner .spin {
  width: 9px;
  height: 9px;
  flex: none;
  border-radius: 50%;
  border: 2px solid currentColor;
  border-top-color: transparent;
  animation: suspend-spin 0.8s linear infinite;
}
@keyframes suspend-spin {
  to {
    transform: rotate(360deg);
  }
}
.readonly-bar.suspended-bar {
  color: var(--gold-ink);
}
/* 网页上显示不了的会话 / 挂起时的底部只读条。 */
.readonly-bar {
  font-size: 12.5px;
  color: var(--ink-faint);
  text-align: center;
  padding: 12px;
  border: 1px dashed var(--line);
  border-radius: 10px;
  background: var(--paper);
}
/* 起会话失败全局错误横幅。 */
.startup-error {
  position: absolute;
  left: 28px;
  right: 28px;
  bottom: 18px;
  /* 右下角同时挤着三样东西：终端浮控（z-index:3）、接管请求卡（fixed，z-index:60），
     以及这条横幅。浮控已按 --term-bottom-inset 让位；接管卡钉在视口右下、够不到那个变量，
     所以横幅自己压过它——横幅是临时的、关掉就让出位置，而它的关闭键必须任何时候都点得着。 */
  z-index: 61;
  display: flex;
  align-items: flex-start;
  gap: 10px;
  padding: 10px 14px;
  background: var(--paper-2);
  border: 1px solid var(--vermilion);
  border-radius: 10px;
  color: var(--vermilion);
  font-size: 13px;
  white-space: pre-wrap;
  box-shadow: 0 4px 16px rgba(0, 0, 0, 0.08);
}
.startup-error .x {
  font-weight: 700;
  flex: none;
}
.startup-error .body {
  flex: 1;
  min-width: 0;
  display: flex;
  flex-direction: column;
  align-items: flex-start;
}
.startup-error .msg {
  display: block;
  font-family: var(--mono);
  font-size: 12px;
  line-height: 1.5;
}
/* 可操作指南：「下一步怎么办」逐条列在 message 下方。 */
.startup-error .guide {
  margin: 8px 0 0;
  padding-left: 18px;
  color: var(--ink-2);
  font-size: 12px;
  line-height: 1.7;
}
.startup-error .guide li {
  margin: 0;
}
/* 「查看详情」（未登录）：轻量描边按钮，点开 LoginHelpDialog（[真机反馈]）。 */
.startup-error .guide-detail {
  margin: 8px 0 0;
  align-self: flex-start;
  background: var(--paper-2);
  color: var(--azure);
  border: 1px solid var(--azure-soft);
  border-radius: 7px;
  padding: 5px 14px;
  font-size: 12.5px;
  font-weight: 600;
  font-family: inherit;
  cursor: pointer;
}
.startup-error .guide-detail:hover {
  background: var(--azure-wash);
}
.startup-error .recovery-cta {
  margin: 10px 0 0;
  align-self: flex-start;
  background: var(--azure-strong);
  color: var(--on-accent);
  border: none;
  border-radius: 7px;
  padding: 6px 16px;
  font-size: 13px;
  font-weight: 600;
  cursor: pointer;
}
.startup-error .recovery-cta:hover {
  filter: brightness(1.05);
}
.startup-error .dismiss {
  flex: none;
  background: none;
  border: none;
  color: var(--ink-faint);
  font-size: 16px;
  cursor: pointer;
}
/* 删除 / 归档二次确认弹窗。 */
.confirm-mask {
  position: fixed;
  inset: 0;
  background: rgba(0, 0, 0, 0.32);
  display: flex;
  align-items: center;
  justify-content: center;
  z-index: 50;
}
.confirm-box {
  width: min(420px, 92vw);
  background: var(--paper-2);
  border: 1px solid var(--line);
  border-radius: 14px;
  padding: 22px 24px;
  box-shadow: 0 12px 40px rgba(0, 0, 0, 0.18);
}
.confirm-box .ttl {
  font-size: 15px;
  font-weight: 600;
  margin-bottom: 8px;
}
.confirm-box .desc {
  font-size: 13px;
  color: var(--ink-2);
  line-height: 1.6;
  margin-bottom: 18px;
}
.confirm-box .desc + .desc {
  margin-top: -10px;
}
.confirm-box .acts {
  display: flex;
  justify-content: flex-end;
  gap: 10px;
}
.confirm-box .btn {
  font-size: 13px;
  padding: 7px 16px;
  border-radius: 8px;
  cursor: pointer;
  font-family: inherit;
  border: 1px solid var(--line);
}
.confirm-box .btn.ghost {
  background: var(--paper-2);
  color: var(--ink-2);
}
.confirm-box .btn.danger {
  background: var(--vermilion);
  border-color: var(--vermilion);
  color: var(--on-accent);
}
/* 归档（非破坏）确认按钮：azure 主色，区别于删除的朱红。 */
.confirm-box .btn.primary {
  background: var(--azure);
  border-color: var(--azure);
  color: var(--on-accent);
}
</style>
