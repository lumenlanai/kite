<script setup lang="ts">
// 输入未确认记录：一行小条，放在终端画面外（画面右下角是智能体自己画状态的地方，不能盖）；
// 点开是叠在终端上的浮层，锚在小条下面。小条只管展开 / 收起，「清除记录」才清空；
// 再次失败时小条重新出现、保持收起，不抢视线。
import { computed, ref, watch } from 'vue'
import { useSessionStore, type InputRecordKind } from '../stores/session'
import { hasVisibleInput, parseInputRecord, type InputKeyId, type InputRecordPart } from '../util/termInputRecord'
import { t } from '../i18n'
import PhraseText from './PhraseText.vue'

const props = defineProps<{ sessionId: string | null | undefined }>()
const session = useSessionStore()
const open = ref(false)

// 每次输入一行，最新的在上面。
const rows = computed(() => {
  const list = props.sessionId ? session.nativeInputRecovery[props.sessionId] ?? [] : []
  const out: { id: string; kind: InputRecordKind; parts: InputRecordPart[] }[] = []
  for (let i = list.length - 1; i >= 0; i--) {
    const parts = parseInputRecord(list[i].raw)
    if (hasVisibleInput(parts)) out.push({ id: list[i].id, kind: list[i].kind, parts })
  }
  return out
})
// 小条上的说法要和实际失败一致：只有一种就说那一种，两种都有就用中性说法。
const title = computed(() => {
  const kinds = new Set(rows.value.map((r) => r.kind))
  if (kinds.size > 1) return t('terminal.inputRecovery.titleMixed')
  return t(kinds.has('unconfirmed') ? 'terminal.inputRecovery.titleUnconfirmed' : 'terminal.inputRecovery.titleNotSent')
})

watch(
  () => rows.value.length === 0,
  (gone) => {
    if (gone) open.value = false
  },
)

const GLYPHS: Partial<Record<InputKeyId, string>> = {
  up: '↑', down: '↓', left: '←', right: '→', home: 'Home', end: 'End', pageUp: 'PgUp', pageDown: 'PgDn', insert: 'Insert', tab: 'Tab', esc: 'Esc',
}
function keyLabel(id: InputKeyId): string {
  if (id === 'backspace') return t('terminal.inputRecovery.keyBackspace')
  if (id === 'delete') return t('terminal.inputRecovery.keyDelete')
  return GLYPHS[id] ?? id
}
function clear() {
  if (props.sessionId) session.dismissNativeInputRecovery(props.sessionId)
}
</script>

<template>
  <div v-if="rows.length" class="tir" data-testid="term-input-recovery">
    <button type="button" class="tir-chip" :aria-expanded="open" data-testid="term-input-recovery-chip" @click="open = !open">
      {{ title }}
    </button>
    <div v-if="open" class="tir-panel" role="region" :aria-label="title" data-testid="term-input-recovery-panel">
      <p class="tir-hint"><PhraseText :text="t('terminal.inputRecovery.hint')" /></p>
      <ol class="tir-list" data-testid="term-input-recovery-text">
        <li v-for="r in rows" :key="r.id" class="tir-row" data-testid="term-input-recovery-row"><template v-for="(p, i) in r.parts" :key="i"><span v-if="p.kind === 'text'">{{ p.text }}</span><kbd v-else class="tir-key">{{ p.kind === 'key' ? keyLabel(p.id) : p.label }}</kbd></template></li>
      </ol>
      <button type="button" class="tir-clear" data-testid="term-input-recovery-clear" @click="clear">{{ t('terminal.inputRecovery.dismiss') }}</button>
    </div>
  </div>
</template>

<style scoped>
.tir { position: relative; flex: none; align-self: flex-start; margin: 6px 28px 0; max-width: calc(100% - 56px); font-size: 12.5px; color: var(--ink); }
.tir-chip { display: block; max-width: 100%; padding: 4px 12px; border: 1px solid var(--line); border-radius: 999px; background: var(--paper-2); color: var(--ink); font: inherit; cursor: pointer; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.tir-chip:hover { border-color: var(--azure-soft); }
.tir-panel { position: absolute; z-index: 25; left: 0; top: calc(100% + 6px); width: min(420px, calc(100vw - 48px)); max-height: min(40vh, 260px); overflow: auto; padding: 10px 12px; box-sizing: border-box; background: var(--paper-2); border: 1px solid var(--line); border-radius: 10px; box-shadow: 0 12px 32px -12px rgba(var(--shadow-rgb), 0.55); }
.tir-hint { margin: 0 0 8px; font-size: 12px; line-height: 1.5; color: var(--ink-faint); }
.tir-list { margin: 0; padding: 0; list-style: none; max-height: min(26vh, 168px); overflow: auto; background: var(--paper); border-radius: 6px; font-family: var(--mono, ui-monospace, monospace); user-select: text; }
.tir-row { padding: 6px 10px; white-space: pre-wrap; overflow-wrap: anywhere; }
.tir-row + .tir-row { border-top: 1px solid var(--line); }
.tir-key { margin: 0 2px; padding: 0 5px; border-radius: 4px; background: var(--line); color: var(--ink-faint); font: inherit; font-size: 11.5px; }
.tir-clear { display: block; margin: 8px 0 0 auto; padding: 4px 10px; border: 1px solid var(--line); border-radius: 6px; background: var(--paper); color: var(--ink); font: inherit; font-size: 12px; cursor: pointer; }
</style>
