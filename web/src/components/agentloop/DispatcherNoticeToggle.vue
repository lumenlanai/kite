<script setup lang="ts">
// 任务对话页头里的「做完后提醒主对话」：开关 + 最近一次的下落。
// 主对话自己在等它时，动静直接交给主对话；没在等时，云鸢在主对话空闲时提醒一句。
import { computed, ref, watch } from 'vue'
import { locale } from '../../i18n'
import { dispatcherNoticeMessages, type DispatcherNoticeState } from '../../i18n/dispatcherNotice'
import { setDispatchNotify } from '../../api/dispatchNotify'
import { agoText } from '../../util/agoText'
import type { SessionDispatcherNotice } from '../../wire/view'

const props = defineProps<{ sessionId: string; notice: SessionDispatcherNotice }>()

const words = computed(() => dispatcherNoticeMessages[locale.value])
const local = ref<SessionDispatcherNotice>({ ...props.notice })
const saving = ref(false)
const failed = ref(false)

watch(
  () => props.notice,
  (next) => {
    if (!saving.value) local.value = { ...next }
  },
  { deep: true },
)

const stateText = computed(() => {
  const states = words.value.states as Record<string, string>
  const key = (local.value.enabled ? local.value.state || 'idle' : 'off') as DispatcherNoticeState
  const text = states[key] ?? states.idle
  if (key === 'delivered' && local.value.at) {
    const ago = agoText(local.value.at)
    return ago ? `${text} · ${ago}` : text
  }
  return text
})

async function toggle() {
  if (saving.value) return
  const next = !local.value.enabled
  const before = { ...local.value }
  saving.value = true
  failed.value = false
  local.value = { ...local.value, enabled: next, state: next ? local.value.state : 'off' }
  try {
    local.value = await setDispatchNotify(props.sessionId, next)
  } catch {
    local.value = before
    failed.value = true
  } finally {
    saving.value = false
  }
}
</script>

<template>
  <div class="dnt" data-testid="dispatcher-notice">
    <button
      type="button"
      role="switch"
      class="dnt-switch"
      :class="{ on: local.enabled }"
      :aria-checked="local.enabled"
      :disabled="saving"
      data-testid="dispatcher-notice-switch"
      @click="toggle"
    >
      <span class="dnt-track" aria-hidden="true"><i></i></span>
      <span class="dnt-label">{{ words.label }}</span>
      <span class="dnt-value">{{ local.enabled ? words.on : words.off }}</span>
    </button>
    <span class="dnt-state" :class="{ warn: failed || local.state === 'failed' || local.state === 'outdated' }" data-testid="dispatcher-notice-state">{{
      failed ? words.saveError : stateText
    }}</span>
  </div>
</template>

<style scoped>
.dnt {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  column-gap: 10px;
  row-gap: 2px;
  min-width: 0;
  font-size: 12px;
}
.dnt-switch {
  flex: none;
  display: inline-flex;
  align-items: center;
  gap: 6px;
  font: inherit;
  font-size: 12px;
  color: var(--ink-2);
  background: none;
  border: 0;
  padding: 2px 0;
  cursor: pointer;
}
.dnt-switch:disabled {
  cursor: progress;
  opacity: 0.7;
}
.dnt-switch:focus-visible {
  outline: 2px solid var(--azure);
  outline-offset: 2px;
  border-radius: 6px;
}
.dnt-track {
  position: relative;
  width: 26px;
  height: 15px;
  border-radius: 999px;
  background: color-mix(in srgb, var(--ink-faint) 60%, transparent);
  transition: background 0.15s ease;
}
.dnt-track i {
  position: absolute;
  top: 2px;
  left: 2px;
  width: 11px;
  height: 11px;
  border-radius: 50%;
  background: var(--paper, #fff);
  transition: transform 0.15s ease;
}
.dnt-switch.on .dnt-track {
  background: var(--azure);
}
.dnt-switch.on .dnt-track i {
  transform: translateX(11px);
}
.dnt-label {
  font-weight: 600;
  color: var(--ink);
}
.dnt-value {
  color: var(--ink-faint);
}
/* 状态句是一整句话：窄了就换到下一行，不截成省略号。 */
.dnt-state {
  flex: 1 1 260px;
  min-width: 0;
  color: var(--ink-faint);
  overflow-wrap: anywhere;
}
.dnt-state.warn {
  color: var(--gold);
}
</style>
