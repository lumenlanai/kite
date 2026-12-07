<script setup lang="ts">
// 「关联项目…」：怎么把这场行动和一个项目连起来。关联由这场行动的主持来做（它能看到你有哪些项目），
// 所以这里只告诉用户怎么说；没有人主持时先说清要先让它有人主持。
import { onBeforeUnmount, onMounted, ref } from 'vue'
import { t } from '../../i18n'

defineProps<{ hosted: boolean }>()
const emit = defineEmits<{ close: [] }>()
const okBtn = ref<HTMLButtonElement | null>(null)
function onKey(e: KeyboardEvent) {
  if (e.key === 'Escape') emit('close')
}
onMounted(() => {
  window.addEventListener('keydown', onKey)
  okBtn.value?.focus()
})
onBeforeUnmount(() => window.removeEventListener('keydown', onKey))
</script>

<template>
  <div class="bpd-mask" data-testid="bind-project-dialog" @click.self="emit('close')">
    <section class="bpd" role="dialog" aria-modal="true" :aria-label="t('projTab.bindTitle')">
      <h2>{{ t('projTab.bindTitle') }}</h2>
      <p>{{ t('projTab.bindBody') }}</p>
      <p v-if="!hosted" class="bpd-warn" data-testid="bind-no-host">{{ t('projTab.bindNoHost') }}</p>
      <div class="bpd-acts"><button ref="okBtn" type="button" class="wb-btn primary" @click="emit('close')">{{ t('common.close') }}</button></div>
    </section>
  </div>
</template>

<style scoped>
.bpd-mask { position: fixed; inset: 0; z-index: var(--z-confirm); display: flex; align-items: center; justify-content: center; padding: 20px; background: rgba(var(--mask-rgb), .4); }
.bpd { box-sizing: border-box; width: min(440px, 100%); padding: 22px 24px; color: var(--ink); background: var(--paper-2); border: 1px solid var(--line); border-radius: 14px; box-shadow: 0 24px 60px -16px rgba(var(--shadow-rgb), .4); }
.bpd h2 { margin: 0 0 10px; font-size: 16px; font-weight: 600; }
.bpd p { margin: 0 0 10px; font-size: 13px; line-height: 1.65; color: var(--ink-2); overflow-wrap: anywhere; }
.bpd .bpd-warn { color: var(--gold); }
.bpd-acts { display: flex; justify-content: flex-end; margin-top: 6px; }
@media (max-width: 600px) {
  .bpd-mask { align-items: flex-end; padding: 0; }
  .bpd { width: 100%; border-radius: 16px 16px 0 0; padding-bottom: calc(18px + env(safe-area-inset-bottom, 0px)); }
}
</style>
