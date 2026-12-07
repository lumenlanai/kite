<script setup lang="ts">
// 对话输入框上方的「容器准备中」提示条：通常 {seconds} 秒左右，加一条细进度条；超过慢线改成「比平时慢一些，还在准备」。
// 两个数只写在这里一处（缺省 20 与 45，口径.P2.3）。这条只是显示，不碰发送按钮的行为。
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { t } from '../../i18n'

const containerLoadingTypicalSec = 20
const containerLoadingSlowSec = 45

const elapsed = ref(0)
let timer: ReturnType<typeof setInterval> | undefined
onMounted(() => {
  const from = Date.now()
  timer = setInterval(() => { elapsed.value = Math.floor((Date.now() - from) / 1000) }, 1000)
})
onBeforeUnmount(() => timer && clearInterval(timer))

const slow = computed(() => elapsed.value >= containerLoadingSlowSec)
const text = computed(() => (slow.value ? t('ctr.loading.slow') : t('ctr.loading', { seconds: containerLoadingTypicalSec })))
// 进度条按慢线走，走到 95% 为止；准备好后这一条整个消失，不会停在满格。
const pct = computed(() => Math.min(95, Math.round((elapsed.value / containerLoadingSlowSec) * 100)))
</script>

<template>
  <div class="cld" role="status" data-testid="container-loading" :data-slow="slow || undefined">
    <p class="cld-text" data-testid="container-loading-text">{{ text }}</p>
    <div class="cld-bar" role="progressbar" aria-valuemin="0" aria-valuemax="100" :aria-valuenow="pct" :aria-label="text"><i :style="{ width: `${pct}%` }"></i></div>
  </div>
</template>

<style scoped>
.cld { display: flex; flex-direction: column; gap: 6px; min-width: 0; padding: 8px 12px; border-radius: 10px; background: var(--paper-3); }
.cld-text { margin: 0; font-size: 12.5px; line-height: 1.5; color: var(--ink-2); overflow-wrap: anywhere; }
.cld[data-slow] .cld-text { color: var(--gold-ink); }
.cld-bar { height: 3px; border-radius: 2px; background: var(--line); overflow: hidden; }
.cld-bar i { display: block; height: 100%; border-radius: 2px; background: var(--azure); transition: width .6s linear; }
@media (prefers-reduced-motion: reduce) { .cld-bar i { transition: none; } }
</style>
