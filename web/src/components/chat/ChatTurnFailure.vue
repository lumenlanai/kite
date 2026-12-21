<script setup lang="ts">
// 本轮失败的原因与下一步：一行原因 + 一句下一步 + 至多一个按钮。码不显示，查不到走「原因不明」那一句。
import { computed } from 'vue'
import { locale, t } from '../../i18n'
import { dsrFailureView, type DsrAction } from '../../util/dsrFailure'
import type { TurnFailure } from '../../wire/events'

const props = defineProps<{ code: string; failure?: TurnFailure | null; modelLabels?: Readonly<Record<string, string>> | null }>()
const emit = defineEmits<{ action: [action: DsrAction] }>()
const view = computed(() => dsrFailureView(props.code, locale.value, props.failure, props.modelLabels))
const actLabel = computed(() => (view.value.action ? t(`dsrUI.act.${view.value.action}` as never) : ''))
</script>

<template>
  <div class="ctf" role="status" data-testid="chat-turn-failure">
    <p class="ctf-reason" data-testid="chat-turn-failure-reason">{{ view.reason }}</p>
    <p v-if="view.next || view.action" class="ctf-next" data-testid="chat-turn-failure-next">
      <span v-if="view.next">{{ view.next }}</span>
      <button v-if="view.action" type="button" class="ctf-btn" data-testid="chat-turn-failure-action" @click="emit('action', view.action)">{{ actLabel }}</button>
    </p>
    <details v-if="view.details" class="ctf-details" data-testid="chat-turn-failure-details">
      <summary>{{ t('dsrUI.fail.details') }}</summary>
      <pre class="ctf-raw">{{ view.details }}</pre>
    </details>
  </div>
</template>

<style scoped>
.ctf { margin: 6px 0 14px; padding: 10px 12px; border: 1px solid var(--line-2); border-radius: 10px; background: var(--paper); font-size: 13px; }
.ctf p { margin: 0; }
.ctf-reason { color: var(--ink); font-weight: 500; }
.ctf-next { margin-top: 4px; display: flex; flex-wrap: wrap; align-items: center; gap: 4px 12px; color: var(--ink-faint); }
.ctf-btn { padding: 3px 10px; border: 1px solid var(--line); border-radius: 8px; background: transparent; color: var(--ink); font: inherit; cursor: pointer; }
.ctf-btn:hover { background: var(--azure-wash); }
.ctf-details { margin-top: 6px; color: var(--ink-faint); }
.ctf-details summary { cursor: pointer; width: fit-content; }
.ctf-raw { margin: 4px 0 0; white-space: pre-wrap; overflow-wrap: anywhere; font: inherit; font-size: 12px; color: var(--ink-soft); }
</style>
