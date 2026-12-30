<script setup lang="ts">
// 配置一个通知渠道：开关 + 支持的事件。保存前不会改列表；失败留在框里说原因。
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { t, type MessageKey } from '../../i18n'
import { lt } from '../../util/opsFormat'
import {
  notifyChannelErrorText,
  patchNotifyChannel,
  type NotifyChannel,
  type NotifyEvent,
} from '../../api/notifyChannels'

const props = defineProps<{ open: boolean; channel: NotifyChannel | null }>()
const emit = defineEmits<{ close: []; saved: [channel: NotifyChannel] }>()

const enabled = ref(false)
const events = ref<NotifyEvent[]>([])
const error = ref('')
const saving = ref(false)

const channelName = computed(() => (props.channel ? lt(props.channel.title) : ''))

watch(
  [() => props.open, () => props.channel],
  ([open, ch]) => {
    if (!open || !ch) return
    enabled.value = ch.enabled
    events.value = [...ch.events]
    error.value = ''
    saving.value = false
  },
  { immediate: true },
)

function toggleEvent(ev: NotifyEvent) {
  const i = events.value.indexOf(ev)
  if (i >= 0) events.value.splice(i, 1)
  else events.value.push(ev)
}

function close() {
  if (!saving.value) emit('close')
}

function onKeydown(e: KeyboardEvent) {
  if (e.key !== 'Escape' || !props.open || saving.value) return
  e.preventDefault()
  e.stopPropagation()
  emit('close')
}

watch(
  () => props.open,
  (open) => {
    if (open) window.addEventListener('keydown', onKeydown)
    else window.removeEventListener('keydown', onKeydown)
  },
  { immediate: true },
)
onBeforeUnmount(() => window.removeEventListener('keydown', onKeydown))

async function save() {
  const ch = props.channel
  if (!ch || saving.value) return
  saving.value = true
  error.value = ''
  try {
    const saved = await patchNotifyChannel(ch.installId, { enabled: enabled.value, events: events.value.slice() })
    emit('saved', saved)
    emit('close')
  } catch (e) {
    error.value = notifyChannelErrorText(e, t('notify.channels.err.save'))
  } finally {
    saving.value = false
  }
}
</script>

<template>
  <Teleport to="body">
    <div v-if="open && channel" class="ncd-mask" @click.self="close">
      <div
        class="ncd"
        role="dialog"
        aria-modal="true"
        :aria-label="t('notify.channels.configureTitle', { name: channelName })"
        data-testid="notify-channel-dialog"
      >
        <header class="ncd-head">
          <h2 class="ncd-title">{{ t('notify.channels.configureTitle', { name: channelName }) }}</h2>
        </header>
        <div class="ncd-body">
          <label class="ncd-check">
            <input v-model="enabled" type="checkbox" data-testid="notify-channel-enabled" />
            <span>{{ t('notify.channels.enabled') }}</span>
          </label>
          <fieldset class="ncd-events">
            <legend>{{ t('notify.channels.events') }}</legend>
            <label v-for="ev in channel.supportedEvents" :key="ev" class="ncd-check">
              <input
                type="checkbox"
                :checked="events.includes(ev)"
                :data-testid="`notify-channel-event-${ev}`"
                @change="toggleEvent(ev)"
              />
              <span>{{ t(`notify.channels.event.${ev}` as MessageKey) }}</span>
            </label>
          </fieldset>
          <p v-if="error" class="ncd-err" role="alert" data-testid="notify-channel-error">{{ error }}</p>
        </div>
        <footer class="ncd-foot">
          <button type="button" class="ncd-btn" :disabled="saving" data-testid="notify-channel-cancel" @click="close">
            {{ t('common.cancel') }}
          </button>
          <button type="button" class="ncd-btn primary" :disabled="saving" data-testid="notify-channel-save" @click="save">
            {{ t('common.save') }}
          </button>
        </footer>
      </div>
    </div>
  </Teleport>
</template>

<style scoped>
.ncd-mask {
  position: fixed;
  inset: 0;
  z-index: var(--z-confirm);
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 20px;
  background: rgba(var(--mask-rgb), 0.4);
}
.ncd {
  width: min(440px, 100%);
  max-height: calc(100dvh - 40px);
  display: flex;
  flex-direction: column;
  overflow: hidden;
  border: 1px solid var(--line);
  border-radius: 14px;
  background: var(--paper-2);
  box-shadow: 0 24px 60px -16px rgba(var(--shadow-rgb), 0.4);
}
.ncd-head {
  flex: none;
  padding: 16px 20px 10px;
  border-bottom: 1px solid var(--line);
}
.ncd-title {
  margin: 0;
  font-size: 15px;
  font-weight: 600;
  color: var(--ink);
  overflow-wrap: anywhere;
}
.ncd-body {
  flex: 1 1 auto;
  min-height: 0;
  overflow-y: auto;
  display: flex;
  flex-direction: column;
  gap: 14px;
  padding: 14px 20px;
}
.ncd-check {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  font-size: 13px;
  color: var(--ink);
  cursor: pointer;
}
.ncd-events {
  display: flex;
  flex-direction: column;
  gap: 9px;
  margin: 0;
  padding: 12px;
  border: 1px solid var(--line);
  border-radius: 9px;
  background: var(--paper);
}
.ncd-events legend {
  padding: 0 4px;
  font-size: 12px;
  font-weight: 600;
  color: var(--ink-2);
}
.ncd-err {
  margin: 0;
  font-size: 12.5px;
  line-height: 1.55;
  color: var(--vermilion);
}
.ncd-foot {
  flex: none;
  display: flex;
  justify-content: flex-end;
  gap: 8px;
  padding: 12px 20px 14px;
  border-top: 1px solid var(--line);
}
.ncd-btn {
  font-family: inherit;
  font-size: 13px;
  min-height: 32px;
  padding: 6px 14px;
  border: 1px solid var(--line);
  border-radius: 7px;
  background: var(--paper-2);
  color: var(--ink-2);
  cursor: pointer;
}
.ncd-btn:hover:not(:disabled) {
  border-color: var(--azure-soft);
  color: var(--azure);
}
.ncd-btn:disabled {
  opacity: 0.5;
  cursor: not-allowed;
}
.ncd-btn.primary {
  background: var(--azure);
  border-color: var(--azure);
  color: var(--on-accent);
}
.ncd-btn.primary:hover:not(:disabled) {
  background: var(--azure-strong);
  color: var(--on-accent);
}
</style>
