<script setup lang="ts">
// 行动的对话页（并入会话页）：选中的那个对话，原地是对话流（轻松模式）或它的终端（极客模式），
// 右边是会话右栏（文件夹默认展开、以会话工作区为根；会话信息、git、用量在另一页签；整栏可收起）。
// 页头（CompanionHead，PENDING 52 方案 A）讲清它是谁（主对话 / 任务对话 / 已交接）、在哪台机器、为了什么、最近一条进展；
// 主对话再加智能体额度、上下文用量与「交接」。看哪一种，由账号的使用方式决定，页上没有「终端 / 对话」开关。
import { computed, ref, watch } from 'vue'
import CompanionHead from './CompanionHead.vue'
import ActionRenameDialog from './ActionRenameDialog.vue'
import SessionStage from '../SessionStage.vue'
import ChatPane from '../chat/ChatPane.vue'
import SessionAside from '../SessionAside.vue'
import HeadBarButton from '../HeadBarButton.vue'
import PopupMenu, { type PopupMenuItem } from '../PopupMenu.vue'
import { useAgentWorkStore } from '../../stores/agentWork'
import { useFleetStore } from '../../stores/fleet'
import { useSessionLifecycle } from '../../composables/useSessionLifecycle'
import { useModeSwitch } from '../../composables/useModeSwitch'
import { useHeadBarCompact } from '../../composables/useHeadBarCompact'
import { toast } from '../../composables/useToast'
import { useAgentFactsStore } from '../../stores/agentFacts'
import { useUiModeStore } from '../../stores/uiMode'
import { chatMountable, noTerminalSession } from '../../util/conversationMount'
import { interpolate, locale, t } from '../../i18n'
import { uiModeMessages } from '../../i18n/uiMode'

// embedded：在带代号的行动页「对话」分页里，代号与主持已在上方说过。
const props = defineProps<{ groupKey: string; sessionId: string; embedded?: boolean }>()
const emit = defineEmits<{ select: [string] }>()
const renaming = ref(false)
// 会话舞台的操作条（关闭会话等）并进页头这一行，终端上方不再单占一行。
const head = ref<InstanceType<typeof CompanionHead> | null>(null)
const barTarget = computed(() => head.value?.barSlot ?? null)
const store = useAgentWorkStore()
const fleet = useFleetStore()
const uiMode = useUiModeStore()

const group = computed(() => store.groups.find((g) => g.key === props.groupKey))
const session = computed(() => group.value?.sessions.find((s) => s.id === props.sessionId))
const role = computed<'main' | 'member' | 'former'>(() => {
  const g = group.value
  const s = session.value
  if (!g || !s) return 'member'
  if (g.main?.id === s.id) return 'main'
  if (g.former.some((x) => x.id === s.id)) return 'former'
  return 'member'
})

// 轻松模式、会话此刻确实答得上才挂对话流（判据只在 util/conversationMount：后台声明了对话页能力，
// 或这条会话没有终端），其余一律是终端，不发任何对话请求。
const agentFacts = useAgentFactsStore()
const { ended: sessionEnded, running: sessionRunning } = useSessionLifecycle(computed(() => session.value ?? null))
const sessionMachine = computed(() => fleet.machines.find((m) => m.id === session.value?.machineId))
// 唯一的例外：这条会话没有终端（后台说它没有终端），极客模式下也只有对话页可看（页头说一句）；有终端的在极客模式仍是终端。
const noTerminalChatOnly = computed(() => noTerminalSession(session.value, sessionMachine.value))
const showChat = computed(() => (uiMode.mode === 'easy' || noTerminalChatOnly.value) && chatMountable(session.value, sessionMachine.value))
const chatOnlyNote = computed(() => showChat.value && uiMode.mode !== 'easy' && noTerminalChatOnly.value)
const noteText = computed(() => t('chat.noTerminalChatOnly', { agent: session.value ? agentFacts.bySession(session.value).display : '' }))

// 对话模式页头的「换成极客模式」：与极客模式页头的「换成对话模式」对称（同一个按钮样式、同一个切换函数、同样的窄屏退让）。
// 只在这个对话有终端可看时给：在跑、不是已结束的记录、不是没有终端的对话。失败用浮层提示，不插进页面。
const modeSwitch = useModeSwitch()
const showToGeek = computed(() => showChat.value && !sessionEnded.value && sessionRunning.value && !noTerminalChatOnly.value)
const headCompact = useHeadBarCompact(barTarget)
const toGeekLabel = computed(() => {
  const w = uiModeMessages[locale.value]
  return modeSwitch.state.value === 'saving' ? w.saving : interpolate(w.switchTo, { mode: w.geekName })
})
async function toGeek() {
  moreOpen.value = false
  const ok = await modeSwitch.switchTo('geek')
  if (!ok && modeSwitch.note.value) toast(modeSwitch.note.value)
}
const moreOpen = ref(false)
const moreBtn = ref<{ $el: HTMLElement } | null>(null)
const moreAnchor = computed(() => moreBtn.value?.$el ?? null)
const moreItems = computed<PopupMenuItem[]>(() => [
  { label: toGeekLabel.value, testid: 'head-to-geek', disabled: modeSwitch.state.value === 'saving', onClick: toGeek },
])

// 终端的输入与尺寸跟着「当前会话」走：选中哪个对话，就把它设为当前会话。
watch(
  () => props.sessionId,
  (id) => {
    if (id) fleet.selectSession(id)
  },
  { immediate: true },
)
</script>

<template>
  <section v-if="group && session" class="ctp" data-testid="companion-panel" :data-role="role">
    <CompanionHead
      ref="head"
      :group="group"
      :session="session"
      :role="role"
      :embedded="embedded"
      @select="(id) => emit('select', id)"
      @rename="renaming = true"
    />
    <ActionRenameDialog
      v-if="renaming && group.taskId"
      :task-id="group.taskId"
      :current="group.name"
      :has-codename="!!group.codename"
      :revision="group.dossierRev"
      @close="renaming = false"
      @renamed="renaming = false; store.refreshRecords()"
    />
    <Teleport v-if="barTarget && showToGeek" :to="barTarget">
      <div class="ctp-bar" data-testid="head-mode-bar">
        <HeadBarButton
          v-if="!headCompact"
          docked
          :disabled="modeSwitch.state.value === 'saving'"
          data-testid="head-to-geek"
          @click="toGeek"
        >{{ toGeekLabel }}</HeadBarButton>
        <template v-else>
          <HeadBarButton
            ref="moreBtn"
            class="ctp-more"
            docked
            :aria-expanded="moreOpen"
            aria-haspopup="menu"
            data-testid="head-more"
            @click="moreOpen = !moreOpen"
          >
            {{ t('session.moreActions') }}
            <i class="wb-ico ctp-more-caret" style="--src: url(/icons/wb/chevron-down.svg)" aria-hidden="true"></i>
          </HeadBarButton>
          <PopupMenu :open="moreOpen" :anchor="moreAnchor" :items="moreItems" :label="t('session.moreActions')" testid="head-more-menu" @close="moreOpen = false" />
        </template>
      </div>
    </Teleport>
    <div class="ctp-body">
      <div class="ctp-term" data-testid="conv-terminal">
        <!-- 已结束的对话一律是只读记录（终端模式下同样）；能不能继续由记录栏现查。 -->
        <ChatPane v-if="sessionEnded" :session="session" source="record" :record-main="role === 'main'" />
        <div v-else-if="chatOnlyNote" class="ctp-chatcol">
          <p class="ctp-note" role="note" data-testid="dsh-chat-only">{{ noteText }}</p>
          <ChatPane :session="session" />
        </div>
        <ChatPane v-else-if="showChat" :session="session" />
        <SessionStage v-else :session="session" :bar-target="barTarget" :chat-switch="chatMountable(session, sessionMachine)" />
      </div>
      <SessionAside class="ctp-aside" :session="session" @upgraded="store.refreshRecords()" />
    </div>
  </section>
</template>

<style scoped>
/* 页头操作槽里的这一组：与极客模式的 .stage-bar.docked 同一种排法（不换行、6px 间距）。 */
.ctp-bar { display: flex; flex: none; align-items: center; justify-content: flex-end; flex-wrap: nowrap; gap: 6px; }
.ctp-more { gap: 4px; }
.ctp-more-caret { width: 12px; height: 12px; }
/* 终端占主视口；右栏固定窄条宽度、可收成一条 rail。窄的时候展开的右栏浮在终端右侧，不把终端挤成一条。 */
.ctp-body {
  position: relative;
  flex: 1 1 auto;
  min-height: 0;
  display: flex;
  container-type: inline-size;
  container-name: ctpbody;
}
.ctp-aside {
  flex: none;
  width: clamp(280px, 24%, 340px);
  min-height: 0;
}
.ctp-aside[data-collapsed='1'] { width: 44px; }
@container ctpbody (max-width: 760px) {
  .ctp-aside:not([data-collapsed='1']) {
    position: absolute;
    top: 0;
    right: 0;
    bottom: 0;
    z-index: 4;
    width: min(320px, 92%);
    box-shadow: -14px 0 30px -18px rgba(var(--shadow-rgb), 0.6);
  }
  .ctp-aside[data-collapsed='1'] { width: 40px; }
}
.ctp {
  display: flex;
  flex-direction: column;
  flex: 1 1 auto;
  align-self: stretch;
  width: 100%;
  min-width: 0;
  min-height: 0;
  height: 100%;
}
.ctp-term {
  position: relative;
  flex: 1 1 auto;
  min-width: 0;
  min-height: 0;
  display: flex;
}
.ctp-term > :deep(*) {
  flex: 1 1 auto;
  min-width: 0;
}
/* 极客模式下的 DeepSeek：对话页上方多一行说明，对话页占满其余高度。 */
.ctp-chatcol {
  display: flex;
  flex-direction: column;
  min-height: 0;
}
.ctp-chatcol > :deep(*:not(.ctp-note)) {
  flex: 1 1 auto;
  min-width: 0;
  min-height: 0;
}
.ctp-note {
  flex: none;
  margin: 0;
  padding: 6px 14px;
  font-size: 12px;
  line-height: 1.6;
  color: var(--ink-2);
  background: var(--paper-2, var(--paper-3));
  border-bottom: 1px solid var(--line, transparent);
  text-wrap: pretty;
  line-break: strict;
}
</style>
