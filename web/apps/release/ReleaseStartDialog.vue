<script setup lang="ts">
// 发布新版本 / 打开验收环境：填版本，先看能不能开始；能就提交，确认卡由云鸢弹出。结果写在输入框下面，弹框往下变高，顶边不动。
// 应用框架不许提交表单，所以按钮和回车直接调用，不用 <form>。
import { computed, onMounted, ref, shallowRef } from 'vue'
import { KButton, KDialog } from '../../packages/kite-app-ui/src'
import type { FlowPlan } from '../../src/wire/flows'
import { lt, t } from './i18n'
import type { ReleaseSource, Slot } from './types'
import { codeOf, sayOf } from './view'

const props = defineProps<{ slotOf: Slot; source: ReleaseSource; /** 从别处带来的版本 */ initial?: string }>()
const emit = defineEmits<{ close: []; done: []; run: [runId: string] }>()
const version = ref(props.initial ?? '')
const input = ref<HTMLInputElement>()
onMounted(() => input.value?.focus())
const plan = shallowRef<FlowPlan>()
const busy = ref(false)
/** 没成的原因 */
const said = ref('')
const changed = ref(false)
const blocked = computed(() => !!plan.value?.blockers.length)
const again = computed(() => !!plan.value?.releasedBefore && !blocked.value)
const label = computed(() => t(again.value ? 'release.start.again' : 'release.start.next'))
function edit(event: Event) { version.value = (event.target as HTMLInputElement).value.trim(); plan.value = undefined; said.value = ''; changed.value = false }
const look = async () => { plan.value = await props.source.preview(props.slotOf.flowId, version.value) }
async function next() {
  if (!version.value || busy.value || blocked.value) return
  busy.value = true
  said.value = ''
  changed.value = false
  try {
    if (!plan.value) { await look(); if (blocked.value || again.value) return }
    await props.source.request(plan.value!)
    emit('done')
  } catch (e) {
    said.value = sayOf(e, 'release.start.failed')
    // 看过之后内容变了，或别处先开始了一次：重新看一遍再由用户决定，不自动提交
    if (['flow_plan_stale', 'flow_blocked', 'flow_run_active'].includes(codeOf(e))) {
      plan.value = undefined
      try { await look(); said.value = ''; changed.value = !blocked.value } catch (x) { said.value = sayOf(x, 'release.start.failed') }
    }
  } finally { busy.value = false }
}
</script>

<template>
  <div class="release-start">
  <KDialog open :title="t(`release.start.${slotOf.kind}`)" :close-label="t('release.close')" @close="emit('close')">
    <div class="release-form">
      <label>{{ t('release.start.version') }}<input ref="input" class="release-input" name="version" autocomplete="off" :value="version" :readonly="busy" data-testid="release-version" @input="edit" @keydown.enter="next()" /></label>
      <div class="release-answer" role="status" data-testid="release-answer">
        <span v-if="said" class="is-bad">{{ said }}</span>
        <template v-else-if="plan && blocked">
          <b>{{ t('release.start.blocked') }}</b>
          <ul>
            <li v-for="(b, i) in plan.blockers" :key="i">{{ lt(b.reason) }} <button v-if="b.next?.kind === 'open_run' && b.next.params?.runId" type="button" class="k-link" @click="emit('run', b.next.params.runId)">{{ t('release.view') }}</button></li>
          </ul>
        </template>
        <span v-else-if="changed">{{ t('release.start.changed', { next: label }) }}</span>
        <span v-else-if="again">{{ t('release.start.before', { version }) }}</span>
      </div>
    </div>
    <template #footer>
      <KButton @click="emit('close')">{{ t('release.cancel') }}</KButton>
      <KButton variant="primary" :disabled="!version || busy || blocked" data-testid="release-next" @click="next()">{{ label }}</KButton>
    </template>
  </KDialog>
  </div>
</template>
