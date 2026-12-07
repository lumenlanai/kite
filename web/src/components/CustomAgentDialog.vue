<script setup lang="ts">
// 「添加其它智能体」/「编辑智能体」弹框：名称 + 启动命令，下面如实列出能做到与做不到的事。
// 弹框高度固定；保存中表单只读、按钮转圈；失败时弹框不关、输入保留，原因走顶部浮层（不在弹框里插任何一行）。
import { computed, nextTick, onBeforeUnmount, onMounted, ref } from 'vue'
import { useMachineActions } from '../composables/useMachineActions'
import { toast, toastError, toastSuccess } from '../composables/useToast'
import { joinCommand, splitCommand } from '../util/agentCaps'
import { t } from '../i18n'
import type { AgentInfo } from '../wire/view'
import type { Machine } from '../wire/view'

const NAME_MAX = 40

const props = defineProps<{ machine: Machine; agent?: AgentInfo }>()
const emit = defineEmits<{ close: []; saved: [] }>()

const actions = useMachineActions()
const editing = !!props.agent?.custom
const name = ref(props.agent?.custom?.display ?? '')
const command = ref(props.agent?.custom ? joinCommand(props.agent.custom.argv) : '')
const busy = ref(false)
const nameInput = ref<HTMLInputElement | null>(null)
const commandInput = ref<HTMLInputElement | null>(null)
const title = computed(() => (editing ? t('agentCustom.titleEdit') : t('agentCustom.titleAdd')))

function close() {
  if (!busy.value) emit('close')
}

async function save() {
  if (busy.value) return
  const display = name.value.trim()
  const argv = splitCommand(command.value)
  // 明显填不对的在这里直接说；其余（重名、找不到命令、已满）由电脑回码。
  if (!display || display.length > NAME_MAX) {
    toastError(t('agentCustom.err.invalid'))
    void nextTick(() => nameInput.value?.focus())
    return
  }
  if (!argv || argv.length === 0) {
    toastError(t('agentCustom.err.invalid'))
    void nextTick(() => commandInput.value?.focus())
    return
  }
  busy.value = true
  try {
    await actions.saveCustom(props.machine, { id: props.agent?.custom?.id, display, argv })
    toastSuccess(editing ? t('agentCustom.saved') : t('agentCustom.added'))
    emit('saved')
    emit('close')
  } catch (e) {
    toast((e as Error).message || t('agentCustom.err.fallback'), 6000, 'error')
  } finally {
    busy.value = false
  }
}

// 输入法组字中的回车只是上屏，不算保存。
function onEnter(e: KeyboardEvent) {
  if (e.isComposing) return
  void save()
}
function onKey(e: KeyboardEvent) {
  if (e.key === 'Escape' && !e.isComposing) close()
}
onMounted(() => {
  window.addEventListener('keydown', onKey)
  void nextTick(() => nameInput.value?.focus())
})
onBeforeUnmount(() => window.removeEventListener('keydown', onKey))
</script>

<template>
  <div class="cad-mask" data-testid="custom-agent-mask" @click.self="close">
    <form class="cad" role="dialog" aria-modal="true" aria-labelledby="cad-title" :aria-busy="busy" data-testid="custom-agent-dialog" @submit.prevent="save">
      <header class="cad-head">
        <h2 id="cad-title" data-testid="custom-agent-title">{{ title }}</h2>
        <button type="button" class="cad-x" :aria-label="t('agentCustom.close')" :disabled="busy" data-testid="custom-agent-close" @click="close">✕</button>
      </header>
      <div class="cad-body">
        <p class="cad-lead" data-testid="custom-agent-lead">{{ t('agentCustom.intro') }}</p>
        <label class="cad-field">
          <span class="cad-label">{{ t('agentCustom.name') }}</span>
          <input ref="nameInput" v-model="name" class="cad-input" type="text" :maxlength="NAME_MAX" :readonly="busy" spellcheck="false" autocomplete="off" data-testid="custom-agent-name" @keydown.enter.prevent="onEnter" />
        </label>
        <label class="cad-field">
          <span class="cad-label">{{ t('agentCustom.command') }}</span>
          <input ref="commandInput" v-model="command" class="cad-input cad-mono" type="text" :readonly="busy" spellcheck="false" autocomplete="off" data-testid="custom-agent-command" @keydown.enter.prevent="onEnter" />
          <span class="cad-eg">{{ t('agentCustom.example') }}</span>
        </label>
        <section class="cad-caps" data-testid="custom-agent-caps">
          <h3>{{ t('agentCustom.can') }}</h3>
          <ul data-testid="custom-agent-can">
            <li>{{ t('agentCustom.can1') }}</li>
            <li>{{ t('agentCustom.can2') }}</li>
          </ul>
          <h3>{{ t('agentCustom.cant') }}</h3>
          <ul data-testid="custom-agent-cant">
            <li>{{ t('agentCustom.cant1') }}</li>
            <li>{{ t('agentCustom.cant2') }}</li>
            <li>{{ t('agentCustom.cant3') }}</li>
            <li>{{ t('agentCustom.cant4') }}</li>
          </ul>
        </section>
      </div>
      <div class="cad-acts">
        <button type="button" class="cad-btn" :disabled="busy" data-testid="custom-agent-cancel" @click="close">{{ t('agentCustom.cancel') }}</button>
        <button type="submit" class="cad-btn primary" :disabled="busy" data-testid="custom-agent-save">
          <i v-if="busy" class="cad-spin" aria-hidden="true"></i>
          <span :class="{ ghost: busy }">{{ t('agentCustom.save') }}</span>
        </button>
      </div>
    </form>
  </div>
</template>

<style scoped>
.cad-mask { position: fixed; inset: 0; z-index: var(--z-confirm); display: flex; align-items: center; justify-content: center; padding: 20px; background: rgba(var(--mask-rgb), .4); }
/* 高度固定：任何提示都走浮层，弹框自己的行不增不减。 */
.cad { display: flex; flex-direction: column; box-sizing: border-box; width: min(480px, 100%); height: min(560px, calc(100dvh - 40px)); padding: 22px 24px 20px; color: var(--ink); background: var(--paper-2); border: 1px solid var(--line); border-radius: 16px; box-shadow: 0 24px 60px -16px rgba(var(--shadow-rgb), .4); }
.cad-head { flex: none; display: flex; align-items: center; gap: 10px; }
.cad-head h2 { flex: 1; min-width: 0; margin: 0; font-size: 18px; font-weight: 600; line-height: 1.35; }
.cad-x { flex: none; width: 28px; height: 28px; font: inherit; font-size: 14px; color: var(--ink-2); background: transparent; border: 0; border-radius: 8px; cursor: pointer; }
.cad-x:hover:not(:disabled) { background: var(--paper-3); }
.cad-body { flex: 1 1 auto; min-height: 0; margin-top: 12px; overflow-y: auto; overscroll-behavior: contain; }
.cad-lead { margin: 0 0 14px; font-size: 13.5px; line-height: 1.7; color: var(--ink-2); text-wrap: pretty; overflow-wrap: anywhere; line-break: strict; }
.cad-field { display: grid; gap: 6px; margin-bottom: 14px; }
.cad-label { font-size: 12.5px; font-weight: 600; color: var(--ink-2); }
.cad-input { display: block; width: 100%; box-sizing: border-box; padding: 9px 12px; font: inherit; font-size: 14px; color: var(--ink); background: var(--paper); border: 1px solid var(--line); border-radius: 8px; outline: none; }
.cad-input:focus { border-color: var(--azure); box-shadow: 0 0 0 3px color-mix(in srgb, var(--azure) 18%, transparent); }
.cad-input[readonly] { color: var(--ink-2); }
.cad-mono { font-family: var(--mono); font-size: 13px; }
.cad-eg { font-size: 12px; line-height: 1.5; color: var(--ink-faint); overflow-wrap: anywhere; }
.cad-caps h3 { margin: 12px 0 4px; font-size: 12.5px; font-weight: 600; color: var(--ink); }
.cad-caps ul { margin: 0; padding-left: 18px; font-size: 13px; line-height: 1.7; color: var(--ink-2); }
.cad-caps li { text-wrap: pretty; overflow-wrap: anywhere; line-break: strict; }
.cad-acts { flex: none; display: flex; justify-content: flex-end; gap: 10px; margin-top: 16px; }
.cad-btn { position: relative; min-width: 76px; padding: 9px 16px; font: inherit; font-size: 13px; color: var(--ink); background: var(--paper); border: 1px solid var(--line); border-radius: 8px; cursor: pointer; }
.cad-btn:disabled { opacity: .6; cursor: default; }
.cad-btn.primary { color: var(--on-accent); background: var(--azure); border-color: var(--azure); }
.cad-btn .ghost { visibility: hidden; }
.cad-spin { position: absolute; inset: 0; margin: auto; width: 14px; height: 14px; border: 2px solid color-mix(in srgb, var(--on-accent) 35%, transparent); border-top-color: var(--on-accent); border-radius: 50%; animation: cad-rot .9s linear infinite; }
@keyframes cad-rot { to { transform: rotate(360deg); } }
@media (prefers-reduced-motion: reduce) { .cad-spin { animation: none; } }
.cad :focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
.cad .cad-input:focus-visible { outline: none; }
@media (max-width: 640px) {
  .cad-mask { align-items: flex-end; padding: 0; }
  .cad { width: 100vw; height: min(560px, 88dvh); border-radius: 16px 16px 0 0; padding: 18px 16px calc(16px + env(safe-area-inset-bottom, 0px)); }
}
</style>
