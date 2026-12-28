<script setup lang="ts">
// 一步的输出：打开时看最后一段，往上翻再取更早的；停在底部时新的行自动跟上，翻上去看时不拽回来。
import { computed, nextTick, onMounted, ref, watch } from 'vue'
import { KDialog, KFailed } from '../../packages/kite-app-ui/src'
import { t } from './i18n'
import { onUpdate } from './live'
import type { Output } from './output'
import type { ReleaseSource } from './types'
import type { FlowStepView } from '../../src/wire/flows'
import { lineOf, sayOf } from './view'

const props = defineProps<{ title: string; runId: string; stepId: string; source: ReleaseSource; output: Output; step?: FlowStepView }>()
const emit = defineEmits<{ close: [] }>()
const log = props.output.log(props.runId, props.stepId)
const lines = computed(() => log.events.map((e) => ({ ...e, text: lineOf(e) })).filter((e) => e.text))
const hasOutput = computed(() => log.events.some((e) => e.level === 'output' && e.text.trim() !== ''))
const exitCode = computed(() => {
  if (typeof props.step?.exitCode === 'number') return props.step.exitCode
  return log.events.find((e) => typeof e.exitCode === 'number')?.exitCode
})
const exitText = computed(() => (typeof exitCode.value === 'number' && !hasOutput.value ? t('release.exitCode', { code: exitCode.value }) : ''))
const box = ref<HTMLElement>()
let bottom = true, height = 0
const read = () => props.output.read(props.runId, props.stepId)

function scrolled() {
  const el = box.value
  if (!el) return
  bottom = el.scrollTop + el.clientHeight >= el.scrollHeight - 24
  if (el.scrollTop < 80 && log.earlier && !log.busy) void props.output.earlier(props.runId, props.stepId)
}
// 前面补了更早的行时，眼前那一行留在原处
watch(() => log.events[0]?.seq, () => { height = box.value?.scrollHeight ?? 0 }, { flush: 'pre' })
watch(() => log.events, async (now, old) => {
  await nextTick()
  const el = box.value
  if (!el) return
  if (old.length && now[0]?.seq < old[0]?.seq) el.scrollTop += el.scrollHeight - height
  else if (bottom) el.scrollTop = el.scrollHeight
})
onMounted(() => { if (box.value) box.value.scrollTop = box.value.scrollHeight; void read() })
onUpdate(props.source, (e) => e.runId === props.runId, read)
</script>

<template>
  <div class="release-wide">
    <KDialog open :title="title" :close-label="t('release.close')" @close="emit('close')">
      <div ref="box" class="release-log" tabindex="0" data-testid="release-log" @scroll.passive="scrolled">
        <KFailed v-if="log.failed" :message="sayOf(log.failed, 'release.failed')" :retry-label="t('release.reload')" @retry="read()" />
        <template v-else>
          <span v-if="!lines.length && !exitText" class="k-dim">{{ t(log.ready ? 'release.none.output' : 'release.loading') }}</span>
          <div v-for="e in lines" :key="e.seq" class="release-line" :data-level="e.level">{{ e.text }}</div>
          <div v-if="exitText" class="release-line" :data-level="exitCode === 0 ? undefined : 'error'" data-testid="release-exit-code">{{ exitText }}</div>
        </template>
      </div>
    </KDialog>
  </div>
</template>
