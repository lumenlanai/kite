<script setup lang="ts">
// 云鸢自带的密钥填写表单（没有版本在插槽 agentKey.fill 给填写框时用，例如个人版）。
// 弹框（AgentKeyFill）与「等你决定」填写卡里用的是同一个表单：embedded 是卡里那一份（卡上已有说明和「暂不填写」，这里只留输入框与保存）。
//
// 值只在本组件的局部变量里：不进仓库、不进地址、不进提示；请求只发一次、不缓存，返回后（成功失败都一样）和卸载时清空，失败了要重新粘贴。
// 结果一律浮层提示，输入框只把已有的边框标成错误态，不在下面插提示条（前后布局不变）。
// 状态以 relay 为准：保存成功或发现钥匙已经变了，都交给调用方去读回（done），这里不自己翻状态。
import { computed, nextTick, onBeforeUnmount, ref } from 'vue'
import { AgentKeyError, fillAgentKey } from '../../api/agentKey'
import PasswordField from '../PasswordField.vue'
import { toast } from '../../composables/useToast'
import { useAgentKeyWords } from '../../composables/useAgentKeyWords'
import type { AgentKeyVersion } from '../../wire/events'

const props = defineProps<{
  agent: string
  intent: 'setup' | 'replace'
  decisionId?: string
  expected?: AgentKeyVersion | null
  embedded?: boolean
  /** 保存成功后不弹「已保存」：卡里的那一份由卡自己翻面；打开的地方自己会说的也不说。 */
  silent?: boolean
}>()
// done(saved)：saved=true 这次写成功了；false 只是要调用方读回现状（钥匙变了 / 卡不在了），不能当成已保存。
const emit = defineEmits<{ done: [saved: boolean]; cancel: []; busy: [boolean] }>()

const words = useAgentKeyWords(() => props.agent)
const value = ref('')
const busy = ref(false)
const invalid = ref(false)
const input = ref<InstanceType<typeof PasswordField>>()
const canSave = computed(() => !busy.value && value.value.trim() !== '')

function setBusy(v: boolean) {
  busy.value = v
  emit('busy', v)
}


async function save() {
  if (!canSave.value) return
  const key = value.value.trim()
  setBusy(true)
  try {
    await fillAgentKey({ decisionId: props.decisionId, intent: props.intent, expected: props.expected, key })
    clear()
    if (!props.embedded && !props.silent) toast(words.value.savedToast, 3500, 'success')
    emit('done', true)
  } catch (e) {
    clear()
    onError(e instanceof AgentKeyError ? e.code : 'request_unavailable')
  } finally {
    setBusy(false)
  }
}

function onError(code: string) {
  const w = words.value
  switch (code) {
    case 'invalid_request':
      invalid.value = true
      void nextTick(() => input.value?.focus())
      return void toast(w.fill.err.invalid, 6000, 'error')
    case 'unauthorized':
      return void toast(w.err.unauthorized, 6000, 'error')
    case 'execution_denied':
      return void toast(w.fill.err.denied, 6000, 'error')
    case 'vault_storage_unconfigured':
      return void toast(w.fill.err.storage, 6000, 'error')
    // 钥匙在打开之后变了（别处刚填过 / 停过）：说一句，交给调用方读回现状。
    case 'conflict':
    case 'superseded':
      toast(w.fill.err.changed, 6000, 'error')
      return emit('done', false)
    // 已保存的那把解不开（数据加密设置变了）：存不进去，读回现状，密钥行会说怎么恢复。
    case 'vault_key_unavailable':
      toast(w.fill.err.failed, 6000, 'error')
      return emit('done', false)
    // 卡已经不在 / 过期：卡读回后原位翻面，自己会说；弹框里说一句再读回。
    case 'expired':
    case 'not_found':
      if (!props.embedded) toast(w.err.gone, 6000, 'error')
      return emit('done', false)
    default:
      return void toast(w.fill.err.failed, 6000, 'error')
  }
}

function clear() {
  value.value = ''
  input.value?.clear()
}
onBeforeUnmount(clear)

defineExpose({ focus: () => input.value?.focus() })
</script>

<template>
  <form class="akf" :class="{ embedded }" data-testid="agent-key-fill-form" autocomplete="off" @submit.prevent="save">
    <label v-if="!embedded" class="akf-label" for="akf-in">{{ words.fill.label }}</label>
    <div class="akf-row">
      <PasswordField
        ref="input"
        v-model="value"
        class="akf-box"
        input-id="akf-in"
        mono
        :invalid="invalid"
        :disabled="busy"
        :aria-label="embedded ? words.fill.label : undefined"
        :show-label="words.fill.show"
        :hide-label="words.fill.hide"
        testid="agent-key-fill-input"
        show-testid="agent-key-fill-show"
        @update:model-value="invalid = false"
      />
      <button v-if="embedded" type="submit" class="wb-btn primary akf-save" :disabled="!canSave" data-testid="agent-key-fill-save">
        <span :class="{ off: busy }">{{ words.fill.save }}</span>
        <span :class="{ off: !busy }" aria-hidden="true">{{ words.fill.saving }}</span>
      </button>
    </div>
    <template v-if="!embedded">
      <p class="akf-note">{{ words.fill.note }}</p>
      <div class="akf-foot">
        <button type="button" class="wb-btn" :disabled="busy" data-testid="agent-key-fill-cancel" @click="emit('cancel')">{{ words.fill.cancel }}</button>
        <button type="submit" class="wb-btn primary akf-save" :disabled="!canSave" data-testid="agent-key-fill-save">
          <span :class="{ off: busy }">{{ words.fill.save }}</span>
          <span :class="{ off: !busy }" aria-hidden="true">{{ words.fill.saving }}</span>
        </button>
      </div>
    </template>
  </form>
</template>

<style scoped>
.akf { display: flex; flex-direction: column; gap: 8px; min-width: 0; }
.akf.embedded { padding: 10px; }
.akf-label { font-size: 12.5px; font-weight: 600; color: var(--ink-2); }
.akf-row { display: flex; flex-wrap: wrap; align-items: center; gap: 8px; min-width: 0; }
.akf-box { flex: 1 1 220px; }
.akf-save > span { grid-area: 1 / 1; text-align: center; white-space: nowrap; }
.akf-save { display: inline-grid; flex: none; height: 38px; }
.off { visibility: hidden; }
.akf-note { margin: 0; font-size: 12px; line-height: 1.55; color: var(--ink-faint); text-wrap: pretty; line-break: strict; }
.akf-foot { display: flex; justify-content: flex-end; gap: 8px; margin-top: 4px; }
</style>
