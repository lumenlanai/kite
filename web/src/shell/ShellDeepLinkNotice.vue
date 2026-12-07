<script setup lang="ts">
// 壳深链通知条（原型 ⑥⑧）：深链落地但目标会话还没随快照到（弱网 / 冷启动）→ 顶部
// 「正在连上这台机器…（Ns）」；等到超时 / 权威快照确认目标不在 → 「目标已不在」短暂提示后自动消隐。
// 状态单一来源 = bridgeAdapter.shellNotice（壳交互收敛纪律）；本组件只渲染，不碰 postMessage。
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { shellNotice } from './bridgeAdapter'
import { t } from '../i18n'

const nowMs = ref(Date.now())
let timer = 0

// 等待态才走秒表；1s 粒度足够（展示用，非精确计时）。
watch(
  () => shellNotice.value?.kind,
  (kind) => {
    window.clearInterval(timer)
    if (kind === 'wait') {
      nowMs.value = Date.now()
      timer = window.setInterval(() => (nowMs.value = Date.now()), 1000)
    }
  },
  { immediate: true },
)
onBeforeUnmount(() => window.clearInterval(timer))

const text = computed(() => {
  const n = shellNotice.value
  if (!n) return ''
  if (n.kind === 'wait') return t('shell.deeplinkWait', { s: Math.max(0, Math.floor((nowMs.value - n.since) / 1000)) })
  return t('shell.deeplinkStale')
})
</script>

<template>
  <div v-if="shellNotice" class="shell-notice" :data-kind="shellNotice.kind" role="status">{{ text }}</div>
</template>

<style scoped>
.shell-notice {
  position: fixed;
  top: calc(var(--m-top-h, 52px) + env(safe-area-inset-top, 0px));
  left: 0;
  right: 0;
  z-index: 60;
  padding: 8px 16px;
  font-size: 13px;
  color: var(--ink-2);
  background: var(--paper-2);
  border-bottom: 1px solid var(--line);
  text-align: center;
}
</style>
