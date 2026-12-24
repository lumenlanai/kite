<script setup lang="ts">
// 依赖没就绪时的内容区本身：缺什么、点哪里补。每行等高，按钮等宽。
import { KButton, KTag } from '../../packages/kite-app-ui/src'
import { lt, locale, t } from './i18n'
import type { DeliveryDependency } from './types'

defineProps<{ items: DeliveryDependency[]; canConnect: boolean }>()
const emit = defineEmits<{ act: [id: string] }>()
const reason = (d: DeliveryDependency) => t(`delivery.dep.${d.state}`, { machine: d.machine ?? '', list: (d.missing ?? []).map(lt).join(locale.value === 'en' ? ', ' : '、') })
</script>

<template>
  <section class="ld" data-testid="delivery-deps">
    <h2>{{ t('delivery.deps.title') }}</h2>
    <p class="ld-note">{{ canConnect ? '' : t('delivery.deps.https') }}</p>
    <ul>
      <li v-for="d in items" :key="d.id" data-testid="delivery-dep" :data-state="d.state">
        <b>{{ lt(d.name) }}</b>
        <KTag v-if="d.optional" small>{{ t('delivery.deps.optional') }}</KTag>
        <span class="ld-why" :class="{ 'is-ok': d.state === 'ready' }" :title="reason(d)">{{ reason(d) }}</span>
        <KButton
          size="sm" class="ld-act" :variant="d.optional || d.state === 'ready' ? 'default' : 'primary'"
          :disabled="d.state === 'ready' || (d.state === 'not_connected' && !canConnect)" @click="emit('act', d.id)"
        >{{ t(`delivery.depAct.${d.state}`) }}</KButton>
      </li>
    </ul>
  </section>
</template>

<style scoped>
.ld { flex: 1 1 auto; display: flex; flex-direction: column; align-items: center; justify-content: center; min-height: 0; padding: 24px 16px; overflow-y: auto; }
.ld h2 { margin: 0; font-size: 18px; font-weight: 600; }
.ld-note { min-height: 22px; margin: 6px 0 14px; color: var(--k-warn); font-size: 13px; line-height: 22px; text-align: center; }
.ld ul { width: min(560px, 100%); margin: 0; padding: 0; border: var(--k-bw) solid var(--k-line); border-radius: 12px; background: var(--k-bg); list-style: none; }
.ld li { display: flex; align-items: center; gap: 8px; height: 56px; padding: 0 14px; }
.ld li + li { border-top: var(--k-bw) solid var(--k-line-2); }
.ld b { flex: none; font-size: 14px; font-weight: 600; }
.ld-why { flex: 1 1 auto; min-width: 0; padding-right: 6px; overflow: hidden; color: var(--k-text-2); font-size: 13px; text-align: right; text-overflow: ellipsis; white-space: nowrap; }
.ld-why.is-ok { color: var(--k-ok); }
.ld-act { flex: none; width: 88px; }
@media (max-width: 680px) { .ld-why { display: -webkit-box; white-space: normal; line-height: 18px; font-size: 12px; -webkit-box-orient: vertical; -webkit-line-clamp: 2; } }
</style>
