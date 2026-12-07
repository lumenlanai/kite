<script setup lang="ts">
// 智能体派出去的会话停下来等你：它卡在终端里的一个原生提示上。
// 网页认出那一处的选项才进「等你决定」，所以这张卡总是带着选项按钮（与会话页的选项条走同一条回选路）；
// 选完它立刻离开牌堆。认不出选项的停顿不进牌堆，只做通知。
import { computed } from 'vue'
import { useSessionStore } from '../../stores/session'
import { useFleetStore } from '../../stores/fleet'
import { useUiModeStore } from '../../stores/uiMode'
import { agentWorkLabel } from '../../stores/agentWork'
import { useOpenSession } from '../../composables/useOpenSession'
import { kite } from '../../api/ws'
import { t, locale } from '../../i18n'
import type { Session } from '../../wire/view'
import type { TermMenuOption } from '../../wire/events'
import { vFullText } from '../../directives/fullText'

const props = defineProps<{ session: Session; dispatcher?: string }>()
// 卡片在「等你决定」弹框里：打开终端后告诉弹框，好让它收起、不挡在终端前面。
const emit = defineEmits<{ opened: []; picked: [who: { machine: string; agent: string }] }>()
const sessionStore = useSessionStore()
const fleet = useFleetStore()
const openSession = useOpenSession()
// 对话模式不给终端入口：同一个按钮进的是对话页，说法随模式走。
const uiMode = useUiModeStore()
const openWord = computed(() => t(uiMode.mode === 'easy' ? 'agentWork.openChat' : 'agentWork.openTerminal'))

// 带代号的行动里：「牵线 · J 设计」停下来等你；没有代号的维持原样。
const label = computed(() => {
  const own = agentWorkLabel(props.session)
  const code = props.session.task?.codename?.trim()
  if (!code) return own
  return `${code} · ${own}`
})
// 「<名字> 停下来等你」：名字可长可短，中文里最后几个字常被挤成一行孤字（「…停下来等/你」）。
// 名字之后那半句是一个短语，整体不拆行——要换行就在名字里换。英文按单词自然折行，不另做处理。
const stoppedParts = computed(() => {
  const marker = '\u0000'
  const whole = t('agentWork.stopped', { name: marker })
  const at = whole.indexOf(marker)
  return at < 0 ? { before: whole, after: '' } : { before: whole.slice(0, at), after: whole.slice(at + marker.length) }
})
const machine = computed(() => fleet.machineLabel(props.session.machineId))
const menu = computed(() => sessionStore.menuOf(props.session.id))
const titleText = computed(() => `${stoppedParts.value.before}${label.value}${stoppedParts.value.after}`)
const subText = computed(() => (props.dispatcher ? `${machine.value} · ${props.dispatcher}` : machine.value))

function pick(opt: TermMenuOption) {
  const m = menu.value
  if (!m) return
  kite.sendTermMenuSelect(props.session.id, m.menuId, opt.index)
  // 选完就收起：这张卡随之离开牌堆，弹框顶上留一句结果。菜单还在的话，终端那边会再报一次、卡再回来。
  sessionStore.clearMenu(props.session.id)
  emit('picked', { machine: machine.value, agent: props.session.agent })
}
</script>

<template>
  <article class="ws" data-testid="waiting-session-card" :data-waiting-session="session.id">
    <div v-full-text="titleText" class="ws-title" tabindex="0">{{ stoppedParts.before }}{{ label }}<span :class="{ 'ws-keep': locale === 'zh' }">{{ stoppedParts.after }}</span></div>
    <div v-full-text="subText" class="ws-sub">
      {{ machine }}<template v-if="dispatcher"> · {{ dispatcher }}</template>
    </div>
    <template v-if="menu">
      <div v-full-text="menu.prompt || t('agentWork.stoppedMenu')" class="ws-hint ws-prompt" tabindex="0">{{ menu.prompt || t('agentWork.stoppedMenu') }}</div>
      <div class="ws-opts" role="group" :aria-label="t('agentWork.stoppedMenu')">
        <button
          v-for="opt in menu.options"
          :key="opt.index"
          type="button"
          class="ws-opt"
          data-testid="waiting-session-option"
          @click="pick(opt)"
        >
          <span v-if="opt.key" class="ws-key">{{ opt.key }}</span>
          <span v-full-text="opt.label" class="ws-opt-label">{{ opt.label }}</span>
        </button>
      </div>
    </template>
    <button type="button" class="ws-open" data-testid="waiting-session-open" @click="openSession(session.id); emit('opened')">
      {{ openWord }}
    </button>
  </article>
</template>

<style scoped>
.ws {
  /* 与待决卡同一张牌的尺寸：标题两行、提示三行截断，选项单行、多了在中间滚动。 */
  box-sizing: border-box;
  display: flex;
  flex-direction: column;
  gap: 8px;
  height: 100%;
  padding: 16px 18px 16px;
  border: 1px solid var(--ask-frame);
  border-radius: 14px;
  background: var(--paper-2);
  min-width: 0;
}
.ws-title {
  text-wrap: pretty;
  flex: none;
  font-size: 15px;
  font-weight: 600;
  line-height: 1.5;
  color: var(--ink);
  overflow-wrap: anywhere;
  outline: none;
  display: -webkit-box;
  -webkit-line-clamp: 2;
  -webkit-box-orient: vertical;
  overflow: hidden;
}
.ws-keep {
  white-space: nowrap;
}
/* 与决策卡同一组 --ask-*：中性外框，强调色只落在这一行（谁在等）。 */
.ws-sub {
  font-size: 11px;
  color: var(--ask-accent);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.ws-sub::before {
  content: '';
  display: inline-block;
  width: 6px;
  height: 6px;
  margin-right: 6px;
  border-radius: 50%;
  background: var(--ask-dot);
  vertical-align: 1px;
}
.ws-hint {
  flex: none;
  font-size: 12.5px;
  line-height: 1.55;
  color: var(--ink-2);
  overflow-wrap: anywhere;
}
.ws-prompt {
  outline: none;
  overflow: hidden;
  display: -webkit-box;
  -webkit-line-clamp: 3;
  -webkit-box-orient: vertical;
}
.ws-title:focus-visible,
.ws-prompt:focus-visible {
  border-radius: 4px;
  box-shadow: 0 0 0 2px var(--azure-soft);
}
.ws-opts {
  flex: 1 1 auto;
  min-height: 0;
  display: flex;
  flex-direction: column;
  gap: 6px;
  overflow-y: auto;
  overscroll-behavior: contain;
}
.ws-opt {
  display: flex;
  align-items: flex-start;
  gap: 6px;
  text-align: left;
  font: inherit;
  font-size: 12.5px;
  line-height: 1.4;
  color: var(--azure-strong);
  background: var(--azure-wash);
  border: 1px solid color-mix(in srgb, var(--azure) 30%, transparent);
  border-radius: 6px;
  padding: 8px 10px;
  cursor: pointer;
  min-width: 0;
  flex: none;
  align-items: center;
}
.ws-opt:hover {
  background: color-mix(in srgb, var(--azure) 16%, var(--azure-wash));
}
.ws-key {
  flex: none;
  font-family: var(--mono);
  font-size: 11px;
  color: var(--ink-2);
}
.ws-opt-label {
  min-width: 0;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.ws-open {
  flex: none;
  margin-top: auto;
  align-self: flex-start;
  font: inherit;
  font-size: 12px;
  font-weight: 600;
  color: var(--azure-strong);
  background: none;
  border: 1px solid color-mix(in srgb, var(--azure) 40%, transparent);
  border-radius: 6px;
  padding: 4px 10px;
  cursor: pointer;
}
.ws-open:hover {
  background: var(--azure-wash);
}
</style>
