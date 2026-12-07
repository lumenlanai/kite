<script setup lang="ts">
// 草稿在两处都改过：让人二选一，不静默覆盖任何一份。Esc 和点遮罩都不会选，必须明确点一个。
import { computed, nextTick, onMounted, ref } from 'vue'
import { locale } from '../../i18n'
import { convMessages } from '../../i18n/conv'

defineProps<{ mine: string; other: string }>()
const emit = defineEmits<{ choose: [choice: 'mine' | 'other'] }>()
const words = computed(() => convMessages[locale.value])
const first = ref<HTMLButtonElement | null>(null)
onMounted(() => void nextTick(() => first.value?.focus()))
</script>

<template>
  <div class="dcd" data-testid="draft-conflict">
    <div class="dcd-card" role="alertdialog" aria-modal="true" aria-labelledby="dcd-title" aria-describedby="dcd-body">
      <h3 id="dcd-title" class="dcd-title">{{ words.conflictTitle }}</h3>
      <p id="dcd-body" class="dcd-body">{{ words.conflictBody }}</p>
      <div class="dcd-cols">
        <section>
          <h4>{{ words.conflictMine }}</h4>
          <pre class="dcd-pre" data-testid="draft-conflict-mine">{{ mine }}</pre>
        </section>
        <section>
          <h4>{{ words.conflictOther }}</h4>
          <pre class="dcd-pre" data-testid="draft-conflict-other">{{ other }}</pre>
        </section>
      </div>
      <div class="dcd-acts">
        <button ref="first" type="button" class="dcd-btn primary" data-testid="draft-conflict-mine-btn" @click="emit('choose', 'mine')">{{ words.conflictUseMine }}</button>
        <button type="button" class="dcd-btn" data-testid="draft-conflict-other-btn" @click="emit('choose', 'other')">{{ words.conflictUseOther }}</button>
      </div>
    </div>
  </div>
</template>

<style scoped>
.dcd { position: fixed; inset: 0; z-index: 60; display: grid; place-items: center; padding: 16px; background: color-mix(in srgb, var(--ink) 38%, transparent); }
.dcd-card { box-sizing: border-box; width: min(560px, 100%); max-height: min(80vh, 640px); overflow-y: auto; padding: 20px 22px; background: var(--paper-2); border: 1px solid var(--line); border-radius: 16px; box-shadow: 0 24px 60px -24px rgba(var(--shadow-rgb), 0.7); }
.dcd-title { margin: 0 0 6px; font-size: 16px; font-weight: 700; color: var(--ink); text-wrap: balance; }
.dcd-body { margin: 0 0 12px; font-size: 13.5px; line-height: 1.6; color: var(--ink-2); text-wrap: pretty; line-break: strict; }
.dcd-cols { display: grid; grid-template-columns: 1fr 1fr; gap: 12px; }
@media (max-width: 520px) { .dcd-cols { grid-template-columns: 1fr; } }
.dcd-cols h4 { margin: 0 0 4px; font-size: 12px; font-weight: 600; color: var(--ink-faint); }
.dcd-pre { margin: 0; max-height: 160px; overflow: auto; padding: 8px 10px; font: inherit; font-size: 12.5px; line-height: 1.55; color: var(--ink); background: var(--paper); border: 1px solid var(--line); border-radius: 8px; white-space: pre-wrap; overflow-wrap: anywhere; }
.dcd-acts { display: flex; flex-wrap: wrap; justify-content: flex-end; gap: 8px; margin-top: 16px; }
.dcd-btn { padding: 7px 16px; font: inherit; font-size: 13px; font-weight: 600; color: var(--ink); cursor: pointer; background: var(--paper-2); border: 1px solid var(--line); border-radius: 8px; }
.dcd-btn.primary { color: var(--on-accent); background: var(--azure); border-color: var(--azure); }
.dcd-btn:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
</style>
