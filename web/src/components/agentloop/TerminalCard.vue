<script setup lang="ts">
import { computed, ref } from 'vue'
import { t } from '../../i18n'
import type { WorkGroup } from '../../stores/agentWork'
import { useSessionStore } from '../../stores/session'
import { terminalColor, terminalOpen, useTerminalDockStore } from '../../stores/terminalDock'
import { listTime } from '../../views/actionCenter/timeText'

const props = defineProps<{ group: WorkGroup; selected?: string }>()
const emit = defineEmits<{ pick: [sid: string]; archive: [taskId: string] }>()
const dock = useTerminalDockStore()
const sessions = useSessionStore()
const showEnded = ref(false)
const entries = computed(() => [...props.group.sessions].sort((a, b) => Date.parse(a.startedAt) - Date.parse(b.startedAt))
  .map((session, index) => {
    const command = session.lastCommand
    const directory = sessions.terminalDirectory[session.id]
    return {
      session,
      color: terminalColor(dock.colorOf(session.id)),
      text: command?.text || (command ? t('terminal.noCommand') : directory?.name || t('terminal.number', { n: index + 1 })),
      title: command?.text || (!command ? directory?.path : undefined),
      kind: command?.text ? 'cmd' : !command && directory ? 'dir' : 'plain',
      active: terminalOpen(session),
      running: terminalOpen(session) && !!command?.running,
    }
  }))
const open = computed(() => entries.value.filter((entry) => entry.active))
// 状态边框（预览，与会话、行动、群聊同一套）：有命令在跑 = 工作中。
const running = computed(() => open.value.some((entry) => entry.running))
const ended = computed(() => entries.value.filter((entry) => !entry.active)
  .sort((a, b) => Date.parse(b.session.endedAt ?? b.session.startedAt) - Date.parse(a.session.endedAt ?? a.session.startedAt)))
const endedCount = computed(() => ended.value.length + (props.group.terminalArchives?.length ?? 0))
const single = computed(() => open.value.length === 1 && !endedCount.value ? open.value[0] : undefined)
const kind = computed(() => {
  const session = entries.value[0]?.session
  const archive = props.group.terminalArchives?.[0]
  return session ? dock.sessionTarget(session).kind : archive?.serverId ? (archive.kind === 'ssh' ? 'ssh' : 'host') : 'device'
})
function pickHead() {
  const live = open.value[open.value.length - 1]
  const recent = ended.value[0]?.session
  const archive = [...(props.group.terminalArchives ?? [])].sort((a, b) =>
    Date.parse(b.endedAt ?? b.createdAt) - Date.parse(a.endedAt ?? a.createdAt))[0]
  if (live) emit('pick', live.session.id)
  else if (archive && (!recent || Date.parse(archive.endedAt ?? archive.createdAt) > Date.parse(recent.endedAt ?? recent.startedAt))) {
    emit('archive', archive.id)
  } else if (recent) emit('pick', recent.id)
}
</script>

<template>
  <div class="ts-row" :class="{ on: entries.some(({session}) => session.id === selected), past: !open.length }"
    data-testid="ac-term-card">
    <button type="button" class="ts-item" :class="{ on: single?.session.id === selected && !!single }" @click="pickHead">
      <i v-if="running" class="kring" data-ring="run" data-testid="ac-term-ring" aria-hidden="true"></i>
      <span class="ts-name">
        <i class="wb-ico ts-ico" style="--src: url(/icons/wb/terminal.svg)" aria-hidden="true"></i>
        <b>{{ group.name }}</b><small class="ts-time">{{ listTime(group.latest) }}</small>
      </span>
      <span v-if="single" class="ts-meta one">
        <i class="ts-c" :style="{ '--tc': single.color }"></i>
        <span class="ts-line" :data-k="single.kind" :title="single.title">{{ single.text }}</span>
        <small v-if="single.running" class="ts-tag" data-run>{{ t('terminal.running') }}</small>
      </span>
      <span v-else class="ts-meta">
        <span class="ts-state">{{ t(`terminal.kind.${kind}`) }} · {{ open.length ? t('terminal.openCount', { n: open.length }) : t('terminal.endedCount', { n: endedCount }) }}</span>
        <span class="ts-dots"><i v-for="entry in open" :key="entry.session.id" :style="{ background: entry.color }"></i></span>
      </span>
    </button>
    <div v-if="!single" class="ts-kids">
      <button v-for="entry in open" :key="entry.session.id" type="button" class="ts-kid" :class="{ on: entry.session.id === selected }"
        data-testid="ac-term" @click="emit('pick', entry.session.id)">
        <i class="ts-c" :style="{ '--tc': entry.color }"></i>
        <span class="ts-line" :data-k="entry.kind" :title="entry.title">{{ entry.text }}</span>
        <small v-if="entry.running" class="ts-tag" data-run>{{ t('terminal.running') }}</small>
      </button>
      <button v-if="endedCount" type="button" class="ts-kid ts-more" :aria-expanded="showEnded" data-testid="ac-term-ended-toggle" @click="showEnded = !showEnded">
        <i class="ts-chev" :class="{ folded: !showEnded }" aria-hidden="true">▾</i>
        <span>{{ t('terminal.endedCount', { n: endedCount }) }}</span>
      </button>
      <template v-if="showEnded">
        <button v-for="entry in ended" :key="entry.session.id" type="button" class="ts-kid dead"
          :class="{ on: entry.session.id === selected }" data-testid="ac-term" @click="emit('pick', entry.session.id)">
          <i class="ts-c dead" :style="{ '--tc': entry.color }"></i>
          <span class="ts-line" :data-k="entry.kind" :title="entry.title">{{ entry.text }}</span>
          <small class="ts-tag">{{ t('terminal.status.ended') }}</small>
        </button>
        <button v-for="(record, index) in group.terminalArchives" :key="record.id" type="button" class="ts-kid dead" @click="emit('archive', record.id)">
          <i class="ts-c dead" style="--tc: var(--ink-faint)"></i>
          <span class="ts-line">{{ t('terminal.number', { n: entries.length + index + 1 }) }}</span>
          <small class="ts-tag">{{ t('terminal.status.ended') }}</small>
        </button>
      </template>
    </div>
  </div>
</template>

<style scoped>
/* 尺寸、底色、选中态与左栏行动行（.ac-item / .ac-task-row）一致 */
.ts-row { margin-bottom: 4px; }
.ts-item { position: relative; display: block; width: 100%; padding: 8px 9px; border: 1px solid transparent; border-radius: 9px; background: none; font: inherit; text-align: left; cursor: pointer; color: inherit; }
.ts-row:hover > .ts-item { background: var(--paper-3); }
.ts-item.on, .ts-row:hover > .ts-item.on { border-color: var(--azure-soft); background: var(--azure-wash); }
.ts-name { display: flex; align-items: center; gap: 7px; min-width: 0; color: var(--ink); font-size: 13px; font-weight: 600; }
.ts-name b { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font-weight: inherit; }
.ts-ico { width: 14px; height: 14px; color: var(--ink-2); }
.ts-time { flex: none; margin-left: auto; padding-left: 6px; color: var(--ink-faint); font-size: 11.5px; font-weight: 400; white-space: nowrap; }
.ts-meta { display: flex; align-items: center; gap: 6px; min-width: 0; margin-top: 3px; padding-left: 21px; font-size: 12px; color: var(--ink-2); }
.ts-state { white-space: nowrap; }
.ts-dots { display: inline-flex; margin-left: auto; }
.ts-dots i { width: 8px; height: 8px; border-radius: 50%; box-shadow: 0 0 0 1.5px var(--paper-2); }
.ts-dots i + i { margin-left: -2px; }
.ts-c { flex: none; width: 7px; height: 7px; border-radius: 50%; background: var(--tc); }
.ts-c.dead { background: transparent; box-shadow: inset 0 0 0 1.5px var(--tc); }
.ts-line { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; color: var(--ink-2); }
.ts-line[data-k='cmd'], .ts-line[data-k='dir'] { font-family: var(--mono); font-size: 11.5px; color: var(--ink); }
.ts-tag { flex: none; margin-left: auto; padding-left: 6px; font-size: 11px; color: var(--ink-2); white-space: nowrap; }
.ts-tag[data-run] { color: var(--teal-ink); }
.ts-kids { display: flex; flex-direction: column; gap: 1px; margin: 2px 0 4px 15px; padding-left: 8px; border-left: 1px solid var(--line); }
.ts-kid { display: flex; align-items: center; gap: 7px; min-width: 0; height: 28px; padding: 0 8px; border: 1px solid transparent; border-radius: 7px; background: none; color: inherit; font: inherit; font-size: 12px; text-align: left; cursor: pointer; }
.ts-kid:hover { background: var(--paper-3); }
.ts-kid.on { border-color: var(--azure-soft); background: var(--azure-wash); }
.ts-kid.dead .ts-line { color: var(--ink-2); }
.ts-more { color: var(--ink-2); }
.ts-chev { display: inline-block; width: 7px; font-style: normal; font-size: 9px; color: var(--ink-2); transition: transform .15s; }
.ts-chev.folded { transform: rotate(-90deg); }
.ts-row.past:not(.on) .ts-name b { color: var(--ink-2); }
/* 窄屏（与 ActionCenterView 的 760 断点一致）：左栏变成横向一条，卡片与行动卡片同宽 */
@media (max-width: 760px) {
  .ts-row { flex: 0 0 auto; width: 216px; margin: 0; }
  .ts-kids { margin: 0 0 2px 12px; }
  .ts-kid { height: 24px; }
}
</style>
