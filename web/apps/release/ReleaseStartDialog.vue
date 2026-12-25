<script setup lang="ts">
// 发布新版本 / 打开验收环境：填版本，先看能不能开始；能就提交，确认卡由云鸢弹出。结果写在输入框下面，弹框往下变高，顶边不动。
// 应用框架不许提交表单，所以按钮和回车直接调用，不用 <form>。
import { computed, onMounted, ref } from 'vue'
import { KButton, KDialog } from '../../packages/kite-app-ui/src'
import type { FlowPlan } from '../../src/wire/flows'
import { lt, t } from './i18n'
import type { ReleaseSource, Slot } from './types'

const props = defineProps<{ slotOf: Slot; source: ReleaseSource }>()
const emit = defineEmits<{ close: []; done: []; run: [runId: string] }>()
const version = ref('')
const input = ref<HTMLInputElement>()
onMounted(() => input.value?.focus())
const plan = ref<FlowPlan>()
const busy = ref(false)
const failed = ref(false)
const blocked = computed(() => !!plan.value?.blockers.length)
const again = computed(() => !!plan.value?.releasedBefore && !blocked.value)
function edit(event: Event) { version.value = (event.target as HTMLInputElement).value.trim(); plan.value = undefined; failed.value = false }
async function next() {
  if (!version.value || busy.value || blocked.value) return
  busy.value = true
  failed.value = false
  try {
    const sure = again.value
    plan.value ??= await props.source.preview(props.slotOf.flowId, version.value)
    if (blocked.value || (again.value && !sure)) return
    await props.source.request(plan.value)
    emit('done')
  } catch { failed.value = true } finally { busy.value = false }
}
</script>

<template>
  <div class="release-start">
  <KDialog open :title="t(`release.start.${slotOf.kind}`)" :close-label="t('release.close')" @close="emit('close')">
    <div class="release-form">
      <label>{{ t('release.start.version') }}<input ref="input" class="release-input" name="version" autocomplete="off" :value="version" :readonly="busy" data-testid="release-version" @input="edit" @keydown.enter="next()" /></label>
      <div class="release-answer" role="status" data-testid="release-answer">
        <span v-if="failed" class="is-bad">{{ t('release.start.failed') }}</span>
        <template v-else-if="plan && blocked">
          <b>{{ t('release.start.blocked') }}</b>
          <ul>
            <li v-for="(b, i) in plan.blockers" :key="i">{{ lt(b.reason) }} <button v-if="b.next?.kind === 'open_run' && b.next.params?.runId" type="button" class="k-link" @click="emit('run', b.next.params.runId)">{{ t('release.view') }}</button></li>
          </ul>
        </template>
        <span v-else-if="again">{{ t('release.start.before', { version }) }}</span>
      </div>
    </div>
    <template #footer>
      <KButton @click="emit('close')">{{ t('release.cancel') }}</KButton>
      <KButton variant="primary" :disabled="!version || busy || blocked" data-testid="release-next" @click="next()">{{ t(again ? 'release.start.again' : 'release.start.next') }}</KButton>
    </template>
  </KDialog>
  </div>
</template>
