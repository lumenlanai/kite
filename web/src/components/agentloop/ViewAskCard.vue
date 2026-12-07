<script setup lang="ts">
// 一张页面卡（「等你决定」牌堆与「调试」页共用同一个组件、同一个 store）：智能体想请你看一眼的页面。
//
// 与 DecisionCard 同一张牌的尺寸、同一套翻页与定位；外观是三种状态共用的页面卡壳（PageCardShell）。
// 分量轻一档——智能体没有停下来等它，所以不用金色，顶边与「谁请你看」用蓝色。三个动作：
//   「打开」——一步到位：开好这一页、落到智能体给的路径、记为已看；
//   「晚些再看」——不改状态，这张移到牌堆末尾，这次打开页面期间不再自动翻回前面；
//   「不用看了」——从这里拿掉（≈ 决策卡的「不需要了」），「调试」页的「已结束」里还查得到。
import { computed } from 'vue'
import type { DebugAsk } from '../../api/debugTunnels'
import { useDecisionsStore } from '../../stores/decisions'
import { agoText } from '../../util/agoText'
import { t } from '../../i18n'
import PageCardShell from './PageCardShell.vue'

const props = defineProps<{
  ask: DebugAsk
  canSnooze?: boolean
  later?: boolean
  /** 卡头状态小标签（「调试」页用：等你看）；牌堆里不显示。 */
  tag?: string
}>()
const emit = defineEmits<{ (e: 'snooze'): void }>()
const store = useDecisionsStore()

const a = computed(() => props.ask)
const busy = computed(() => store.isViewBusy(a.value.id))
const title = computed(() => a.value.title?.trim() || t('debug.port', { port: a.value.port }))
const agent = computed(() => a.value.agent || t('debug.ask.localAgent'))
const from = computed(() => t('debug.ask.machineAgent', { machine: a.value.machineLabel, agent: agent.value }))
const where = computed(() => (a.value.path ? t('debug.ask.portPage', { port: a.value.port, path: a.value.path }) : t('debug.port', { port: a.value.port })))
const ago = computed(() => agoText(a.value.createdAt))
</script>

<template>
  <PageCardShell
    :data-view-id="a.id"
    :asker="t('inbox.view.asks', { name: agent })"
    :asker-full="from"
    :title="title"
    :note="a.note"
    :focus="a.reviewFocus"
    focus-links
    :addr="where"
    :from="from"
    :ago="ago"
    :tag="tag"
    tone="az"
    :later-tag="later ? t('inbox.view.laterTag') : ''"
    :busy="busy"
    @open-path="(path: string) => store.openView(a, path)"
  >
    <template #status>
      <span v-if="store.isViewConnecting(a.id)" role="status">{{ t('dbg.connecting') }}</span>
      <button
        type="button"
        class="vc-link"
        :disabled="busy"
        :title="t('inbox.view.skipHint')"
        data-testid="view-ask-skip"
        @click="store.skipView(a)"
      >{{ t('inbox.view.skip') }}</button>
    </template>
    <template #actions>
      <button
        v-if="canSnooze"
        type="button"
        class="vc-later"
        :disabled="busy"
        :title="t('inbox.view.laterHint')"
        data-testid="view-ask-later"
        @click="emit('snooze')"
      >{{ t('inbox.view.later') }}</button>
      <button type="button" class="vc-open" :disabled="busy" data-testid="view-ask-open" @click="store.openView(a)">
        {{ busy ? t('dbg.checking') : store.isViewConnecting(a.id) ? t('dbg.retry') : t('inbox.view.open') }}
      </button>
    </template>
  </PageCardShell>
</template>
