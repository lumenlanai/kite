<script setup lang="ts">
// 设备页右栏「名称 / 默认工作目录 / 默认智能体」的修改弹框：一次改一项，居中、点保存才提交。
// 选择控件与提交口径和机器设置弹框「基本设置」共用（DefaultFolderPicker / DefaultAgentPicker / commitBasics），
// 不另起一套。不复用整个机器设置弹框：它离线时打不开，而这三项离线也能改，且单项修改不该背着整页设置。
import { computed, nextTick, onBeforeUnmount, onMounted, ref } from 'vue'
import DefaultFolderPicker from './DefaultFolderPicker.vue'
import DefaultAgentPicker from './DefaultAgentPicker.vue'
import { useMachineActions } from '../composables/useMachineActions'
import { MACHINE_NAME_MAX } from '../util/machineName'
import { basicsChanged, basicsValue, commitBasics, defaultAgentChoices, type BasicsField } from '../util/machineDefaults'
import { t } from '../i18n'
import type { Machine } from '../wire/view'

const props = defineProps<{ machine: Machine; field: BasicsField; label: string }>()
const emit = defineEmits<{ close: [] }>()

const actions = useMachineActions()
const draft = ref(basicsValue(props.machine, props.field))
const busy = ref(false)
const err = ref('')
const card = ref<HTMLFormElement | null>(null)
const nameInput = ref<HTMLInputElement | null>(null)

const changed = computed(() => basicsChanged(props.machine, props.field, draft.value))
const agentChoices = computed(() => defaultAgentChoices(props.machine))
const title = computed(() => t(`dev.edit.${props.field}.title`))
const lead = computed(() => t(`dev.edit.${props.field}.lead`))

function close() {
  if (!busy.value) emit('close')
}
async function save() {
  if (busy.value) return
  if (!changed.value) return emit('close')
  busy.value = true
  err.value = ''
  try {
    await commitBasics(actions, props.machine, props.field, draft.value)
    emit('close')
  } catch (e) {
    err.value = (e as Error).message || t('dev.edit.failed')
    if (props.field === 'name') nextTick(() => nameInput.value?.focus())
  } finally {
    busy.value = false
  }
}
// 名称框回车保存；输入法组字中的回车只是上屏，不算保存。
function onNameEnter(e: KeyboardEvent) {
  if (e.isComposing) return
  save()
}
// Esc 取消；目录浏览器开着时它自己处理 Esc，这里不跟着关。
function onKey(e: KeyboardEvent) {
  if (e.key !== 'Escape' || e.isComposing) return
  if (document.querySelector('.dp-overlay')) return
  close()
}
onMounted(() => {
  window.addEventListener('keydown', onKey)
  nextTick(() => {
    if (props.field === 'name') {
      nameInput.value?.focus()
      nameInput.value?.select()
    } else {
      card.value?.querySelector<HTMLInputElement>('input[type="radio"]:checked')?.focus()
    }
  })
})
onBeforeUnmount(() => window.removeEventListener('keydown', onKey))
</script>

<template>
  <div class="mbd-mask" data-testid="dev-edit-mask" @click.self="close">
    <form
      ref="card" class="mbd" :class="`mbd-${field}`" role="dialog" aria-modal="true" aria-labelledby="mbd-title"
      :aria-busy="busy" :data-field="field" data-testid="dev-edit-dialog" @submit.prevent="save"
    >
      <header class="mbd-head">
        <h2 id="mbd-title">{{ title }}</h2>
        <p class="mbd-for"><i class="wb-ico" style="--src: url(/icons/wb/monitor.svg)" aria-hidden="true"></i><span>{{ label }}</span></p>
      </header>
      <p class="mbd-lead">{{ lead }}</p>

      <div class="mbd-body">
        <template v-if="field === 'name'">
          <input
            ref="nameInput" v-model="draft" class="mbd-input" type="text" :maxlength="MACHINE_NAME_MAX" :disabled="busy"
            :placeholder="machine.hostname || machine.id" :aria-label="title" spellcheck="false" autocomplete="off"
            data-testid="dev-rename-input" @keydown.enter.prevent="onNameEnter"
          />
          <p class="mbd-hint">{{ machine.hostname ? t('dev.edit.name.hint', { host: machine.hostname }) : t('dev.edit.name.hintNoHost') }}</p>
        </template>
        <template v-else-if="field === 'folder'">
          <p v-if="machine.defaultWorkspaceStale" class="mbd-warn" data-testid="dev-edit-stale">{{ t('dev.folder.stale') }}</p>
          <div class="mbd-scroll">
            <DefaultFolderPicker v-model="draft" :machine="machine" :busy="busy" />
          </div>
        </template>
        <div v-else class="mbd-scroll">
          <DefaultAgentPicker v-model="draft" :machine="machine" :choices="agentChoices" :busy="busy" />
        </div>
      </div>

      <p v-if="err" class="mbd-err" role="alert" data-testid="dev-edit-err">{{ err }}</p>
      <div class="mbd-acts">
        <button type="button" class="mbd-btn" :disabled="busy" data-testid="dev-edit-cancel" @click="close">{{ t('common.cancel') }}</button>
        <button type="submit" class="mbd-btn primary" :disabled="busy || !changed" data-testid="dev-edit-save">{{ busy ? t('dev.edit.saving') : t('common.save') }}</button>
      </div>
    </form>
  </div>
</template>

<style scoped>
/* 与同页语音助手设备设备弹框（LanlanDeviceDialogs .dlg）同一套尺度：遮罩、16px 圆角、24px 内边距、按钮权重；窄屏改底部抽屉。 */
.mbd-mask { position: fixed; inset: 0; z-index: var(--z-confirm); display: flex; align-items: center; justify-content: center; padding: 20px; background: rgba(var(--mask-rgb), .4); }
.mbd { display: flex; flex-direction: column; width: min(460px, 100%); max-height: calc(100dvh - 40px); box-sizing: border-box; padding: 24px; color: var(--ink); background: var(--paper-2); border: 1px solid var(--line); border-radius: 16px; box-shadow: 0 24px 60px -16px rgba(var(--shadow-rgb), .4); }
.mbd-folder { width: min(580px, 100%); }
.mbd-head { display: grid; gap: 6px; }
.mbd-head h2 { margin: 0; font-size: 18px; font-weight: 600; line-height: 1.35; }
.mbd-for { display: flex; align-items: center; gap: 6px; min-width: 0; margin: 0; font-size: 12.5px; color: var(--ink-2); }
.mbd-for .wb-ico { width: 13px; height: 13px; color: var(--ink-faint); }
.mbd-for span { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.mbd-lead { margin: 14px 0 0; font-size: 13.5px; line-height: 1.7; color: var(--ink-2); word-break: keep-all; overflow-wrap: anywhere; text-wrap: pretty; }
.mbd-body { display: flex; flex-direction: column; min-height: 0; margin-top: 16px; }
/* 选项多时只有列表滚动，标题与按钮始终可见；上下各留一条细线提示可滚。 */
.mbd-scroll { min-height: 0; overflow-y: auto; margin: 0 -10px; padding: 0 10px; overscroll-behavior: contain; }
.mbd-folder .mbd-scroll, .mbd-agent .mbd-scroll { border-block: 1px solid var(--line); padding-block: 8px; margin-inline: -24px; padding-inline: 14px; }
.mbd-input { display: block; width: 100%; box-sizing: border-box; padding: 10px 12px; font: inherit; font-size: 15px; color: var(--ink); background: var(--paper); border: 1px solid var(--line); border-radius: 8px; outline: none; transition: border-color .15s, box-shadow .15s; }
.mbd-input:focus { border-color: var(--azure); box-shadow: 0 0 0 3px color-mix(in srgb, var(--azure) 18%, transparent); }
.mbd-hint { margin: 8px 0 0; font-size: 12px; line-height: 1.6; color: var(--ink-faint); overflow-wrap: anywhere; }
.mbd-warn { margin: 0 0 12px; padding: 9px 12px; font-size: 12.5px; line-height: 1.6; color: var(--ink); background: color-mix(in srgb, var(--warn-ink, #b7791f) 10%, transparent); border-radius: 8px; text-wrap: pretty; }
.mbd-err { margin: 14px 0 0; font-size: 13px; line-height: 1.6; color: var(--verm-ink, var(--vermilion)); }
.mbd-acts { display: flex; justify-content: flex-end; gap: 10px; margin-top: 22px; }
.mbd-btn { min-width: 76px; padding: 9px 16px; font: inherit; font-size: 13px; color: var(--ink); background: var(--paper); border: 1px solid var(--line); border-radius: 8px; cursor: pointer; }
.mbd-btn:hover:not(:disabled) { border-color: var(--azure-soft, var(--line)); }
.mbd-btn:disabled { opacity: .5; cursor: default; }
.mbd-btn.primary { color: var(--on-accent); background: var(--azure); border-color: var(--azure); }
.mbd-btn.primary:hover:not(:disabled) { background: var(--azure-strong, var(--azure)); }
.mbd :focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
.mbd .mbd-input:focus-visible { outline: none; }
@media (max-width: 600px) {
  .mbd-mask { align-items: flex-end; padding: 0; }
  .mbd, .mbd-folder { width: 100%; max-height: 92dvh; padding: 22px 18px calc(18px + env(safe-area-inset-bottom, 0px)); border-radius: 18px 18px 0 0; }
  .mbd-folder .mbd-scroll, .mbd-agent .mbd-scroll { margin-inline: -18px; padding-inline: 8px; }
  .mbd-acts .mbd-btn { flex: 1; }
}
</style>
