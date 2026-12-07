<script setup lang="ts">
import { computed } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import MarkdownRenderer from '../components/MarkdownRenderer.vue'
import { t } from '../i18n'

const props = defineProps<{ documents?: Record<string, string> }>()
const route = useRoute()
const router = useRouter()

const kind = computed(() => String(route.params.kind || ''))
const md = computed(() => {
  if (props.documents && Object.prototype.hasOwnProperty.call(props.documents, kind.value)) return props.documents[kind.value]
  return ''
})
</script>

<template>
  <div class="policy">
    <div class="policy-bar">
      <button type="button" class="policy-back" @click="router.back()">{{ t('policy.back') }}</button>
    </div>
    <div class="policy-body">
      <MarkdownRenderer v-if="md" :text="md" />
      <p v-else class="policy-empty">{{ t('policy.placeholder') }}</p>
    </div>
  </div>
</template>

<style scoped>
.policy {
  min-height: 100vh;
  background: var(--paper);
  display: flex;
  flex-direction: column;
}
.policy-bar {
  position: sticky;
  top: 0;
  background: var(--paper-2);
  border-bottom: 1px solid var(--line);
  padding: 8px 14px;
  padding-top: max(8px, env(safe-area-inset-top));
}
.policy-back {
  min-height: 44px;
  display: inline-flex;
  align-items: center;
  background: none;
  border: none;
  color: var(--azure);
  font-size: 14px;
  font-family: inherit;
  cursor: pointer;
  padding: 0 6px;
}
.policy-body {
  flex: 1;
  width: 100%;
  max-width: 720px;
  margin: 0 auto;
  padding: 18px 20px 40px;
  padding-bottom: max(40px, env(safe-area-inset-bottom));
}
.policy-empty {
  color: var(--ink-faint);
  font-size: 13px;
  text-align: center;
  padding: 40px 0;
}
</style>
