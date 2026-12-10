<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { t, tn } from '../../i18n'
import { useSessionActions } from '../../composables/useSessionActions'
import { terminalColor, terminalEndedText, terminalOpen, useTerminalDockStore } from '../../stores/terminalDock'
import type { Session } from '../../wire/view'
import AnchoredPopover from '../AnchoredPopover.vue'
import ConfirmDialog from '../ConfirmDialog.vue'
import TerminalView from '../TerminalView.vue'

const props = defineProps<{ session: Session; name: string }>()
const emit = defineEmits<{ removed: [] }>()
const dock = useTerminalDockStore()
const actions = useSessionActions()
const live = computed(() => terminalOpen(props.session))
const tab = computed(() => dock.tabs.find((item) => item.sid === props.session.id))
const removeOpen = ref(false)
const removeBusy = ref(false)
const removeFailed = ref(false)
const action = ref<HTMLElement | null>(null)

watch(() => props.session.id, (id) => {
  dock.inline = id
  removeOpen.value = false
  removeFailed.value = false
}, { immediate: true })
onBeforeUnmount(() => {
  if (dock.inline === props.session.id) dock.inline = ''
})
const status = computed(() => {
  if (!live.value) return t('terminal.status.ended')
  if (props.session.suspendedAt) return t('terminal.suspended')
  const command = props.session.lastCommand
  if (command?.running) return t('terminal.running')
  return t(command?.exitCode ? 'terminal.commandFailed' : 'terminal.status.live')
})
async function remove() {
  if (removeBusy.value || live.value) return
  const selected = props.session
  removeBusy.value = true
  removeFailed.value = false
  try {
    await actions.remove(selected)
    if (props.session.id === selected.id) emit('removed')
  } catch {
    if (props.session.id === selected.id) removeFailed.value = true
  } finally {
    removeBusy.value = false
    removeOpen.value = false
  }
}
</script>

<template>
  <section class="tp" data-testid="ac-term-pane">
    <header class="tp-h">
      <i class="tp-c" :style="{ background: terminalColor(dock.colorOf(session.id)) }"></i>
      <b class="tp-name">{{ name }}</b>
      <span v-if="session.lastCommand?.text" class="tp-cmd" :title="session.lastCommand.text">{{ session.lastCommand.text }}</span>
      <span class="tp-st">{{ status }}</span>
      <div class="tp-buttons">
        <button type="button" class="wb-btn" data-testid="ac-term-pop" @click="dock.openSession(session.id)">{{ t('terminal.popOut') }}</button>
        <span ref="action">
          <button v-if="live" type="button" class="wb-btn" data-testid="ac-term-end" :disabled="!tab || dock.ending.has(tab.id)"
            @click="tab && dock.askEnd(tab)">{{ t('terminal.end') }}</button>
          <button v-else type="button" class="wb-btn" @click="removeOpen = true">{{ t('terminal.remove') }}</button>
        </span>
      </div>
      <AnchoredPopover :open="!dock.open && (!!dock.endFailures || removeFailed)" :anchor="action" placement="bottom-end" role="tooltip"
        :width="260" :restore-focus="false" initial-focus="none" :label="t('terminal.title')"
        @close="dock.endFailures = 0; removeFailed = false">
        <p class="tp-tip">{{ removeFailed ? t('terminal.removeFailed') : tn('terminal.endFailures', dock.endFailures, { n: dock.endFailures }) }}</p>
      </AnchoredPopover>
    </header>
    <div class="tp-term">
      <TerminalView :key="session.id" :session-id="session.id" :active="dock.inline === session.id && !dock.open" watch-when-active />
      <p v-if="!live && session.code" class="tp-ended">{{ terminalEndedText(session.code) }}</p>
    </div>
    <ConfirmDialog :open="removeOpen" :busy="removeBusy" :title="t('terminal.removeTitle')" :message="t('terminal.removeBody')"
      :confirm-label="t('terminal.remove')" danger @confirm="remove" @cancel="removeOpen = false" />
  </section>
</template>

<style scoped>
.tp { display: flex; flex: 1; flex-direction: column; min-width: 0; min-height: 0; width: 100%; height: 100%; }
.tp-h { display: flex; align-items: center; flex: none; flex-wrap: wrap; min-height: 48px; gap: 8px; padding: 8px 12px 8px 14px; border-bottom: 1px solid var(--line); font-size: 13px; }
.tp-c { width: 8px; height: 8px; border-radius: 50%; flex: none; }
.tp-name, .tp-cmd, .tp-st { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.tp-cmd { font-family: var(--mono); font-size: 12px; color: var(--ink-2); }
.tp-st { color: var(--ink-2); font-size: 12px; }
.tp-buttons { margin-left: auto; display: flex; gap: 6px; }
.tp-term { position: relative; flex: 1; min-height: 0; display: flex; background: var(--paper); }
.tp-term > :deep(.term-host) { flex: 1; min-width: 0; }
.tp-ended { position: absolute; bottom: 8px; left: 12px; right: 12px; width: fit-content; margin: 0; padding: 6px 10px; border-radius: 8px; background: var(--paper-2); color: var(--ink-2); }
.tp-tip { margin: 0; padding: 10px; }
</style>
