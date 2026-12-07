<script setup lang="ts">
import { ref } from 'vue'
import { t } from '../../i18n'
import OnboardModal from '../OnboardModal.vue'

defineProps<{ links?: { id: string; to: string; title: string; description: string }[] }>()
const onboardOpen = ref(false)
</script>

<template>
  <section class="csh" data-testid="cold-start-hint" aria-labelledby="csh-title">
    <h4 id="csh-title" class="csh-title">{{ t('cold.title') }}</h4>
    <p class="csh-lead">{{ t('cold.lead') }}</p>
    <ul class="csh-list">
      <li v-if="!links">
        <button type="button" class="csh-link csh-connect" aria-haspopup="dialog" @click="onboardOpen = true">
          <b>{{ t('create.manage.pane.computers.connect') }}</b>
        </button>
      </li>
      <li v-for="link in links" :key="link.id">
        <RouterLink class="csh-link" :to="link.to" :data-testid="link.id">
          <b>{{ link.title }}</b><small>{{ link.description }}</small>
        </RouterLink>
      </li>
    </ul>
    <OnboardModal v-if="onboardOpen" :open="onboardOpen" @close="onboardOpen = false" />
  </section>
</template>

<style scoped>
.csh { display: flex; flex-direction: column; gap: 6px; min-width: 0; padding: 12px 14px; border: 1px solid var(--line); border-radius: 12px; background: var(--paper-2); color: var(--ink); }
.csh-title { margin: 0; font-size: 13.5px; font-weight: 600; }
.csh-lead { margin: 0; font-size: 12.5px; color: var(--ink-2); }
.csh-list { display: flex; flex-direction: column; gap: 4px; margin: 0; padding: 0; list-style: none; }
.csh-link { display: flex; flex-direction: column; gap: 2px; min-height: 44px; padding: 8px 10px 8px 24px; position: relative; border-radius: 9px; color: inherit; text-decoration: none; }
.csh-connect { width: 100%; justify-content: center; border: 0; background: transparent; font: inherit; text-align: start; cursor: pointer; }
.csh-link:hover { background: var(--paper-3); }
.csh-link:focus-visible { outline: 2px solid var(--azure); outline-offset: 1px; }
/* ▸ 是装饰：由样式画，不进文案文字。 */
.csh-link::before { content: '▸'; content: '▸' / ''; position: absolute; left: 8px; top: 8px; color: var(--azure-ink); }
.csh-link b { font-size: 13px; font-weight: 600; color: var(--azure-ink); }
.csh-link small { font-size: 12px; line-height: 1.5; color: var(--ink-faint); }
</style>
