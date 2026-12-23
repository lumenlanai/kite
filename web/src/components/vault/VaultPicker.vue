<script setup lang="ts">
// 从保险箱里选一份：只有名称、用在哪、什么时候到期。先出 5 份，其余点「再看」。
import { ref } from 'vue'
import { t } from '../../i18n'
import type { VaultItem } from '../../wire/vault'
import { expiryText, pickable, usedText } from '../settings/vaultText'

defineProps<{ items: VaultItem[]; modelValue: string; disabled?: boolean }>()
const emit = defineEmits<{ 'update:modelValue': [id: string] }>()
const shown = ref(5)
</script>

<template>
  <ul class="wb-card vp" data-testid="connect-saved">
    <li v-for="x in items.slice(0, shown)" :key="x.id">
      <label :class="{ on: modelValue === x.id, no: !pickable(x) }">
        <input type="radio" name="connect-item" :value="x.id" :checked="modelValue === x.id" :disabled="disabled || !pickable(x)" @change="emit('update:modelValue', x.id)" />
        <span class="n"><b>{{ x.name }}</b><small>{{ x.usedBy.length ? t('vault.pick.usedBy', { names: usedText(x) }) : usedText(x) }}</small></span>
        <span class="e" :data-tone="x.status">{{ expiryText(x) }}</span>
      </label>
    </li>
  </ul>
  <button v-if="items.length > shown" type="button" class="vp-more" @click="shown += 10">{{ t('vault.pick.more', { n: Math.min(10, items.length - shown) }) }}</button>
</template>

<style scoped>
.vp { margin: 0; padding: 0; list-style: none; background: var(--paper); }
.vp li + li { border-top: 1px solid var(--line-2); }
.vp label { display: flex; align-items: center; gap: 10px; min-height: 52px; padding: 7px 14px; box-sizing: border-box; cursor: pointer; }
.vp label.on { background: var(--azure-wash); }
.vp label.no { cursor: not-allowed; }
.vp label.no b { color: var(--ink-2); }
.vp input { flex: none; margin: 0; accent-color: var(--azure); }
/* 单选圆点由浏览器画：深色主题下跟着变暗，否则没选中的也是一块白。 */
:root[data-theme='dark'] .vp input { color-scheme: dark; }
.vp .n { flex: 1 1 auto; min-width: 0; }
.vp b { display: block; font-size: 13px; font-weight: 600; color: var(--ink); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.vp small { display: block; font-size: 12px; color: var(--ink-2); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.vp .e { flex: none; font-size: 12px; color: var(--ink-2); }
.vp .e[data-tone='expiring'] { color: var(--gold-ink); }
.vp .e[data-tone='expired'], .vp .e[data-tone='rejected'] { color: var(--verm-ink); }
.vp-more { margin-top: 8px; padding: 2px 0; border: 0; background: none; color: var(--azure-ink); font: inherit; font-size: 12.5px; cursor: pointer; }
</style>
