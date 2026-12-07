<script setup lang="ts">
// 「调试」页里「已打开」与「已结束」的页面卡：和「等你看」是同一张卡（PageCardShell），只是卡头小标签和底部不同。
//   已打开：左边一句「还能看 1 小时 48 分」，紧跟文字按钮「续期」；右边「复制地址」「打开」。
//          「关闭这一页」会让这个地址立刻失效，所以点了先在原位确认一次（行内确认，不撑高卡片）。
//   已结束：整张置灰、只读，底部只说明是你拿掉的还是已经到期。
import { computed } from 'vue'
import { agoText } from '../../util/agoText'
import { t } from '../../i18n'
import InlineConfirm from '../ui/InlineConfirm.vue'
import PageCardShell from './PageCardShell.vue'
import type { ReviewFocus } from '../../wire/events'

const props = defineProps<{
  phase: 'open' | 'ended'
  title: string
  note?: string
  focus?: ReviewFocus
  machine: string
  agent?: string
  port: number
  path?: string
  /** 已打开：开始时间；已结束：处理时间。 */
  at?: string
  /** 已打开：还能看多久，如「1 小时 48 分」（已到期时为「已到期」）。 */
  left?: string
  outcome?: 'opened' | 'ignored' | 'withdrawn' | 'expired' | 'closed'
  connecting?: boolean
  busy?: boolean
  copied?: boolean
}>()
const emit = defineEmits<{ open: []; copy: []; renew: []; close: [] }>()

const agent = computed(() => props.agent || t('debug.ask.localAgent'))
const from = computed(() => t('debug.ask.machineAgent', { machine: props.machine, agent: agent.value }))
const addr = computed(() => (props.path ? t('debug.ask.portPage', { port: props.port, path: props.path }) : t('debug.port', { port: props.port })))
const ago = computed(() => {
  const a = agoText(props.at)
  return a && props.phase === 'ended' ? t('dbg.card.handled', { ago: a }) : a
})
const tag = computed(() => {
  if (props.phase === 'open') return t('dbg.state.open')
  if (props.outcome === 'ignored') return t('dbg.state.ignored')
  if (props.outcome === 'withdrawn') return t('dbg.state.withdrawn')
  if (props.outcome === 'expired') return t('dbg.state.expired')
  return t('dbg.state.closed')
})
const status = computed(() => {
  if (props.phase === 'open' && (props.busy || props.connecting)) return t(props.busy ? 'dbg.checking' : 'dbg.connecting')
  if (props.phase === 'ended') {
    if (props.outcome === 'ignored') return t('dbg.endedIgnored')
    if (props.outcome === 'withdrawn') return t('dbg.endedWithdrawn')
    if (props.outcome === 'expired') return t('dbg.endedExpired')
    return t('dbg.endedClosed')
  }
  return props.left === t('debug.expired') ? props.left : t('dbg.card.left', { left: props.left ?? '' })
})
</script>

<template>
  <PageCardShell
    :asker="t('dbg.card.asked', { name: agent })"
    :asker-full="from"
    :title="title"
    :note="note"
    :focus="focus"
    :addr="addr"
    :from="from"
    :ago="ago"
    :tag="tag"
    :tone="phase === 'open' ? 'ok' : ''"
    :dim="phase === 'ended'"
    :busy="busy"
  >
    <template #status>
      <span class="vc-left-text" data-testid="dbg-left">{{ status }}</span>
      <button
        v-if="phase === 'open'"
        type="button"
        class="vc-link"
        :disabled="busy"
        :title="t('debug.renewHint')"
        data-testid="dbg-renew"
        @click="emit('renew')"
      >{{ t('debug.renew') }}</button>
    </template>
    <template v-if="phase === 'open'" #actions>
      <button type="button" class="vc-copy" data-testid="dbg-copy" @click="emit('copy')">
        {{ copied ? t('common.copied') : t('debug.copyLink') }}
      </button>
      <button type="button" class="vc-open" :disabled="busy" data-testid="dbg-open" @click="emit('open')">
        {{ busy ? t('dbg.checking') : connecting ? t('dbg.retry') : t('inbox.view.open') }}
      </button>
    </template>
    <template v-if="phase === 'open'" #foot>
      <div class="vc-foot dc-close">
        <InlineConfirm
          :label="t('dbg.closePage')" :confirm-label="t('dbg.card.closeYes')" :cancel-label="t('dbg.card.closeNo')"
          :disabled="busy" testid="dbg-close" @confirm="emit('close')"
        />
      </div>
    </template>
  </PageCardShell>
</template>

<style scoped>
.dc-close {
  display: flex;
  justify-content: flex-end;
  min-height: 26px;
}
</style>
