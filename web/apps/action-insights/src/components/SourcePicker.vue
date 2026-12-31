<script setup lang="ts">
// 选一个会话当出处：点开才读最近的，输入代号再搜。清单浮在字段上面，不挤动弹框。
import { nextTick, onBeforeUnmount, ref } from 'vue'
import { KButton, type KiteApp } from '../../../../packages/kite-app-ui/src'
import { readTool } from '../api'
import { t } from '../i18n'

interface Choice { id: string; codename: string }
const props = defineProps<{ app: KiteApp; taken: string[]; disabled?: boolean }>()
const emit = defineEmits<{ pick: [choice: Choice] }>()

const root = ref<HTMLElement>()
const open = ref(false)
const query = ref('')
const choices = ref<Choice[] | null>(null)
const failed = ref(false)
let seq = 0
let timer: ReturnType<typeof setTimeout> | undefined

async function load() {
  const mine = ++seq
  const word = query.value.trim()
  choices.value = null
  failed.value = false
  try {
    const got = await readTool<{ actions?: Choice[] }>(props.app, 'kite_find_action', word ? { query: word } : { limit: 30 })
    if (mine === seq) choices.value = (got.actions ?? []).filter((x) => x.codename && !props.taken.includes(x.id))
  } catch {
    if (mine === seq) failed.value = true
  }
}
function search() {
  clearTimeout(timer)
  timer = setTimeout(load, 250)
}
const outside = (event: Event) => { if (!root.value?.contains(event.target as Node)) close() }
async function show() {
  if (open.value) return close()
  open.value = true
  query.value = ''
  addEventListener('pointerdown', outside, true)
  void load()
  await nextTick()
  root.value?.querySelector('input')?.focus()
}
function close() {
  open.value = false
  seq++
  clearTimeout(timer)
  removeEventListener('pointerdown', outside, true)
}
onBeforeUnmount(close)
function leave() {
  close()
  root.value?.querySelector('button')?.focus()
}
function pick(choice: Choice) {
  emit('pick', { id: choice.id, codename: choice.codename })
  leave()
}
</script>

<template>
  <div ref="root" class="so" @keydown.esc="open && ($event.stopPropagation(), leave())">
    <KButton size="sm" :disabled="disabled" :aria-expanded="open" data-testid="rule-source-add" @click="show">{{ t('rules.edit.pickSource') }}</KButton>
    <div v-if="open" class="so-pop" data-testid="rule-source-pop">
      <input v-model="query" maxlength="200" :placeholder="t('rules.edit.searchSource')" :aria-label="t('rules.edit.searchSource')" data-testid="rule-source-search" @input="search" />
      <p v-if="failed" class="so-note">{{ t('rules.err.sources') }} <button type="button" class="k-link" @click="load">{{ t('actionInsights.retry') }}</button></p>
      <p v-else-if="!choices" class="so-note">{{ t('actionInsights.loading') }}</p>
      <p v-else-if="!choices.length" class="so-note" data-testid="rule-source-empty">{{ t(query.trim() ? 'rules.edit.noMatch' : 'rules.edit.noChoices') }}</p>
      <ul v-else>
        <li v-for="c in choices" :key="c.id"><button type="button" :data-testid="`rule-source-${c.id}`" @click="pick(c)">{{ c.codename }}</button></li>
      </ul>
    </div>
  </div>
</template>

<style scoped>
.so { position: relative; }
.so-pop { position: absolute; bottom: calc(100% + 4px); left: 0; z-index: 3; display: flex; flex-direction: column; width: min(320px, 100%); height: 232px; padding: 6px; border: var(--k-bw) solid var(--k-line); border-radius: 10px; background: var(--k-surface); box-shadow: var(--k-shadow-lg); }
.so-pop input { flex: none; width: 100%; padding: 6px 9px; border: var(--k-bw) solid var(--k-line); border-radius: 7px; background: var(--k-bg); color: var(--k-text); font: inherit; font-size: 13px; }
.so-note { margin: 0; padding: 12px 8px; color: var(--k-text-3); font-size: 12.5px; }
.so-pop ul { flex: 1 1 auto; min-height: 0; margin: 5px 0 0; padding: 0; overflow-y: auto; list-style: none; }
.so-pop li button { width: 100%; min-height: 30px; padding: 4px 9px; border: 0; border-radius: 6px; background: none; color: var(--k-text); font: inherit; font-size: 13px; text-align: left; overflow-wrap: anywhere; cursor: pointer; }
.so-pop li button:hover, .so-pop li button:focus-visible { background: var(--k-accent-bg); }
.k-link { padding: 2px 4px; border: 0; background: none; color: var(--k-accent); font: inherit; cursor: pointer; }
</style>
