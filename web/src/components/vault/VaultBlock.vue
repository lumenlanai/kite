<script setup lang="ts">
// 保险箱区块：凡是要把密钥交给云鸢保管的地方，录入都放在这一块里，和页面自己的表单分开。
// 装了密钥保管应用时，同一个位置、同一个外框，标题换成那个应用，里面放它自己的框。
import PhraseText from '../PhraseText.vue'

defineProps<{ title: string; sub?: string; note?: string; keeper?: 'builtin' | 'app'}>()
</script>

<template>
  <section class="vb" :aria-label="title" data-testid="vault-block" :data-keeper="keeper ?? 'builtin'">
    <header class="vb-h"><i class="wb-ico" style="--src: url(/icons/wb/shield.svg)" aria-hidden="true"></i><div><b>{{ title }}</b><span v-if="sub"><PhraseText :text="sub" /></span></div></header>
    <div class="vb-b"><slot /></div>
    <p v-if="note" class="vb-n" data-testid="vault-block-note"><PhraseText :text="note" /></p>
  </section>
</template>

<style scoped>
.vb { --vb-line: color-mix(in srgb, var(--teal-ink) 34%, var(--line)); border: 1px solid var(--vb-line); border-radius: 12px; background: var(--paper-2); overflow: hidden; }
.vb-h { display: flex; align-items: flex-start; gap: 8px; min-height: 42px; box-sizing: border-box; padding: 8px 16px; border-bottom: 1px solid var(--vb-line); background: var(--teal-wash); font-size: 13px; line-height: 1.6; }
.vb-h > div { display: flex; flex: 1 1 auto; flex-wrap: wrap; gap: 2px 8px; min-width: 0; padding-top: 2px; }
.vb-h .wb-ico { flex: none; margin-top: 5px; width: 16px; height: 16px; color: var(--teal-ink); }
.vb-h b { font-weight: 600; color: var(--ink); }
.vb-h span { color: var(--ink-2); font-size: 12.5px; text-wrap: pretty; line-break: strict; }
.vb-b { padding: 14px 16px; }
.vb-n { margin: 0; padding: 10px 16px; border-top: 1px solid var(--line-2); font-size: 12.5px; line-height: 1.7; color: var(--ink-2); text-wrap: pretty; line-break: strict; }
</style>
