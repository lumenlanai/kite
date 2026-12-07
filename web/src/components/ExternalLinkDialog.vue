<script setup lang="ts">
// App 根挂载一个由 linkGate 驱动的外部链接确认框。
// 显示完整地址、突出域名；按钮只有「打开」「复制链接」；关的方式与其它浮层一致（点蒙版、关闭按钮、Esc）。
import { computed, ref, watch } from 'vue'
import ViewerOverlay from './ViewerOverlay.vue'
import { useLinkGateStore } from '../stores/linkGate'
import { copyText } from '../util/clipboard'
import { t } from '../i18n'

const gate = useLinkGateStore()
const copied = ref<'' | 'ok' | 'failed'>('')
// 收回动画期间仍显示刚才那个地址。
const shown = ref<URL | null>(null)
watch(
  () => gate.pending,
  (u) => {
    if (u) {
      shown.value = u
      copied.value = ''
    }
  },
  { immediate: true },
)
const parts = computed(() => {
  const u = shown.value
  if (!u) return null
  return { head: `${u.protocol}//`, host: u.host, tail: `${u.pathname === '/' && !u.search && !u.hash ? '' : u.pathname}${u.search}${u.hash}` }
})
async function copy() {
  if (!shown.value) return
  copied.value = (await copyText(shown.value.href)) ? 'ok' : 'failed'
}
</script>

<template>
  <ViewerOverlay :open="!!gate.pending" :anchor="gate.anchor" :label="t('linkGate.title')" testid="link-gate" @close="gate.dismiss()">
    <section v-if="parts" class="elg" data-testid="link-gate-card">
      <h2 class="elg-title">{{ t('linkGate.title') }}</h2>
      <p class="elg-host" data-testid="link-gate-host">{{ parts.host }}</p>
      <p class="elg-url" data-testid="link-gate-url"><span class="dim">{{ parts.head }}</span><b>{{ parts.host }}</b><span class="dim">{{ parts.tail }}</span></p>
      <p class="elg-hint">{{ t('linkGate.hint') }}</p>
      <p v-if="copied === 'failed'" class="elg-warn" role="alert">{{ t('linkGate.copyFailed') }}</p>
      <div class="elg-btns">
        <button type="button" class="elg-btn" data-testid="link-gate-copy" @click="copy">{{ copied === 'ok' ? t('linkGate.copied') : t('linkGate.copy') }}</button>
        <button type="button" class="elg-btn primary" data-testid="link-gate-open" @click="gate.proceed()">{{ t('linkGate.open') }}</button>
      </div>
    </section>
  </ViewerOverlay>
</template>

<style scoped>
.elg {
  box-sizing: border-box;
  width: min(460px, calc(100vw - 32px));
  padding: 22px 22px 18px;
  border: 1px solid var(--line);
  border-radius: 14px;
  background: var(--paper-2);
  box-shadow: 0 24px 60px rgba(var(--shadow-rgb), 0.28);
}
.elg-title {
  margin: 0 40px 12px 0;
  font-size: 16px;
  font-weight: 600;
  color: var(--ink);
}
.elg-host {
  margin: 0 0 6px;
  font-size: 18px;
  font-weight: 600;
  color: var(--ink);
  overflow-wrap: anywhere;
}
.elg-url {
  margin: 0;
  max-height: 120px;
  overflow: auto;
  padding: 8px 10px;
  border-radius: 8px;
  background: var(--paper-3);
  font: 12.5px/1.55 var(--mono);
  color: var(--ink);
  word-break: break-all;
  user-select: all;
}
.elg-url .dim {
  color: var(--ink-faint);
}
.elg-hint {
  margin: 12px 0 0;
  /* 折行均匀：窄屏上末行不会只剩一两个字（孤字）。 */
  text-wrap: balance;
  font-size: 13px;
  line-height: 1.6;
  color: var(--ink-2);
}
.elg-warn {
  margin: 8px 0 0;
  font-size: 12.5px;
  color: var(--verm-ink);
}
.elg-btns {
  display: flex;
  justify-content: flex-end;
  gap: 10px;
  margin-top: 18px;
}
.elg-btn {
  min-width: 88px;
  height: 34px;
  padding: 0 16px;
  border: 1px solid var(--line);
  border-radius: 8px;
  background: var(--paper-2);
  font: inherit;
  font-size: 13.5px;
  color: var(--ink);
  cursor: pointer;
}
.elg-btn:hover {
  background: var(--paper-3);
}
.elg-btn.primary {
  border-color: var(--azure);
  background: var(--azure);
  color: var(--on-accent);
}
.elg-btn.primary:hover {
  filter: brightness(1.05);
}
.elg-btn:focus-visible {
  outline: 2px solid var(--azure);
  outline-offset: 2px;
}
</style>
