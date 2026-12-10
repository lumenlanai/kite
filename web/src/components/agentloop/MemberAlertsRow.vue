<script setup lang="ts">
// 「成员动态提醒」一行：成员动态浮钮与抽屉拿掉之后，提醒设置住在这里——代号行动在概览的「分路」下面，
// 轻量行动在对话页右栏「会话」页签的最上面。
// 一句话说清现在哪些动态会送到主对话、普通提醒至少隔多久；「修改」打开原来那只设置弹框，存的仍是同一份（智能体侧 set_member_events 不动）。
// 设置从成员动态接口随带的 prefs 里读，不另起接口；同一次读取里最近几条「模型报错停下」也列在这一行下面（每条一句原因，文案按码查表）。
import { computed, ref, watch } from 'vue'
import { interpolate, locale } from '../../i18n'
import { getMemberEvents, memberKinds, modelStopOfEvent, type MemberEvent, type MemberKind, type MemberPrefs } from '../../api/memberEvents'
import { memberEventsMessages, memberKindLabel } from '../../i18n/memberEvents'
import { modelStopTime } from '../../i18n/modelStop'
import ModelStopLine from '../modelstop/ModelStopLine.vue'
import MemberEventsSettingsDialog from './MemberEventsSettingsDialog.vue'
import SessionLaneTag from './SessionLaneTag.vue'
import { useFleetStore } from '../../stores/fleet'
import { useAgentFactsStore } from '../../stores/agentFacts'

// 往回看多少条动态里找「模型报错停下」；最多列几条。
const STOPS_SCAN = 40
const STOPS_SHOWN = 3
const props = defineProps<{ taskId: string; writable: boolean }>()
const fleet = useFleetStore()
const agentFacts = useAgentFactsStore()
// 这条停下所在会话那一家的登录方式（后台给的）；会话已不在机群里就没有。
const loginOf = (sessionId: string) => {
  const s = fleet.sessions.find((x) => x.id === sessionId)
  return s ? agentFacts.cap(agentFacts.bySession(s), 'login') : undefined
}
const words = computed(() => memberEventsMessages[locale.value])
const prefs = ref<MemberPrefs>()
const stops = ref<MemberEvent[]>([])
const failed = ref(false)
const editing = ref(false)

watch(
  () => props.taskId,
  async (id) => {
    prefs.value = undefined
    stops.value = []
    failed.value = false
    try {
      const page = await getMemberEvents(id, { limit: STOPS_SCAN })
      prefs.value = page.prefs
      stops.value = page.events.filter((e) => e.kind === 'session.stalled_by_model').slice(-STOPS_SHOWN).reverse()
    } catch (err) {
      console.warn('member alert settings unavailable', err)
      failed.value = true
    }
  },
  { immediate: true },
)

const label = (kind: MemberKind) => memberKindLabel(kind, words.value)
const stopWhen = (e: MemberEvent) => modelStopTime(e.at, locale.value)
const summary = computed(() => {
  const p = prefs.value
  if (!p) return ''
  const on = memberKinds.filter((k) => p.events.includes(k))
  if (on.length === memberKinds.length) return words.value.rowAll
  if (!on.length) return words.value.rowNone
  return interpolate(words.value.rowSome, { list: on.map(label).join(words.value.listSep) })
})
const gap = computed(() => (prefs.value ? interpolate(words.value.rowGap, { n: prefs.value.intervalSeconds }) : ''))
function onSaved(value: MemberPrefs) {
  prefs.value = value
  editing.value = false
}
</script>

<template>
  <section class="mar" data-testid="aov-member-alerts">
    <h3 class="mar-h">{{ words.settingsTitle }}</h3>
    <div class="wb-card mar-row">
      <p v-if="failed" class="mar-t faint">{{ words.rowError }}</p>
      <p v-else-if="!prefs" class="mar-t faint">{{ words.olderLoading }}</p>
      <p v-else class="mar-t" data-testid="aov-member-alerts-text">{{ summary }}<span class="mar-gap">{{ gap }}</span></p>
      <button v-if="prefs && writable" type="button" class="wb-btn mar-edit" data-testid="aov-member-alerts-edit" @click="editing = true">{{ words.edit }}</button>
    </div>
    <section v-if="stops.length" class="mar-stops" data-testid="aov-member-stops">
      <h4 class="mar-sh">{{ words.stopsTitle }}</h4>
      <ul class="mar-list">
        <li v-for="e in stops" :key="e.cursor" class="wb-card mar-stop" data-testid="aov-member-stop">
          <p class="mar-who"><span class="mar-label"><SessionLaneTag :session="fleet.sessions.find((s) => s.id === e.sessionId)" /><span class="mar-name" data-testid="aov-member-stop-name">{{ e.detail?.title || words.unknown }}</span></span><span class="mar-when">{{ stopWhen(e) }}</span></p>
          <ModelStopLine :stop="modelStopOfEvent(e)" :login="loginOf(e.sessionId)" :can-terminal="false" />
        </li>
      </ul>
    </section>
    <MemberEventsSettingsDialog v-if="editing && prefs" :prefs="prefs" :label="label" @close="editing = false" @saved="onSaved" />
  </section>
</template>

<style scoped>
.mar { margin: 0; }
.mar-h { display: flex; align-items: center; gap: 8px; margin: 0 0 10px; font-size: 13px; font-weight: 600; color: var(--ink-2); }
.mar-row { display: flex; flex-wrap: wrap; align-items: center; gap: 8px 14px; padding: 10px 14px; }
.mar-t { flex: 1 1 auto; min-width: 0; margin: 0; font-size: 13px; line-height: 1.6; color: var(--ink); text-wrap: pretty; line-break: strict; }
.mar-t.faint { color: var(--ink-faint); }
.mar-gap { margin-left: 10px; color: var(--ink-faint); font-size: 12.5px; }
.mar-stops { margin: 14px 0 0; }
.mar-sh { margin: 0 0 8px; font-size: 12.5px; font-weight: 600; color: var(--ink-2); }
.mar-list { display: flex; flex-direction: column; gap: 8px; margin: 0; padding: 0; list-style: none; }
.mar-stop { display: flex; flex-direction: column; gap: 6px; min-width: 0; padding: 10px 14px; }
.mar-who { display: flex; align-items: baseline; justify-content: space-between; gap: 10px; min-width: 0; margin: 0; font-size: 13px; }
.mar-label { display: flex; flex: 1; align-items: center; gap: 6px; min-width: 0; }
.mar-name { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font-weight: 600; color: var(--ink); }
.mar-when { flex: none; font-size: 12px; color: var(--ink-faint); }
.mar-edit { flex: none; padding: 3px 12px; font-size: 12px; }
</style>
