<script setup lang="ts">
// 顶栏下方的全站提示条外壳（挂 App.vue 桌面 Topbar 下）：订阅、网页更新、存储超额三条共用这一份。
// 一个色点 + 一列文字 + 右侧按钮；文字与按钮由使用方放进来，用公共类名 tb-msg / tb-sub / tb-cta / tb-ghost / tb-x 套样式。
// 显示与否由使用方 v-if 决定：挂上就把自己的高度记进 --kite-banner-h（lib/bannerHeight.ts，多条求和），卸载即清，
// 让固定高的三栏壳按横幅高收缩，避免 100vh 溢出双滚动条。
import { nextTick, onBeforeUnmount, onMounted, ref } from 'vue'
import { setBannerHeight } from '../lib/bannerHeight'

const props = defineProps<{
  /** 高度记账用的名字，每条提示各用各的。 */
  ledger: string
  /** info = 蓝色提示；warn = 琥珀注意（不用红——都不是出错）。 */
  tone: 'info' | 'warn'
}>()

const el = ref<HTMLElement | null>(null)
let ro: ResizeObserver | null = null
const measure = () => setBannerHeight(props.ledger, el.value ? el.value.offsetHeight : 0)
onMounted(async () => {
  await nextTick()
  measure()
  if (el.value && typeof ResizeObserver !== 'undefined') {
    ro = new ResizeObserver(() => measure())
    ro.observe(el.value)
  }
})
onBeforeUnmount(() => {
  ro?.disconnect()
  setBannerHeight(props.ledger, 0)
})
</script>

<template>
  <div ref="el" class="top-banner" :data-tone="tone" role="status">
    <span class="tb-dot" aria-hidden="true"></span>
    <div class="tb-text"><slot /></div>
    <slot name="actions" />
  </div>
</template>

<style scoped>
.top-banner {
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 9px 16px;
  font-size: 13px;
  line-height: 1.5;
  border-bottom: 1px solid var(--line);
  flex-wrap: wrap;
}
.top-banner[data-tone='info'] {
  background: var(--azure-wash);
  color: var(--azure-strong);
  border-bottom-color: var(--azure-soft);
}
.top-banner[data-tone='warn'] {
  background: var(--gold-wash);
  color: var(--gold-ink);
  border-bottom-color: var(--gold-line);
}
.tb-dot {
  width: 7px;
  height: 7px;
  border-radius: 50%;
  flex: none;
  background: currentColor;
}
.tb-text {
  display: flex;
  flex-direction: column;
  min-width: 0;
  flex: 1;
  text-wrap: balance;
}
:slotted(.tb-msg) {
  font-weight: 600;
}
:slotted(.tb-sub) {
  font-size: 11.5px;
  font-weight: 400;
  opacity: 0.85;
}
:slotted(.tb-cta),
:slotted(.tb-ghost) {
  flex: none;
  font-size: 12.5px;
  font-weight: 600;
  font-family: inherit;
  border-radius: 8px;
  padding: 6px 14px;
  cursor: pointer;
  border: 1px solid currentColor;
  background: transparent;
  color: inherit;
}
:slotted(.tb-cta:hover) {
  background: color-mix(in srgb, currentColor 12%, transparent);
}
:slotted(.tb-ghost) {
  border-color: transparent;
  font-weight: 500;
}
:slotted(.tb-ghost:hover) {
  background: color-mix(in srgb, currentColor 10%, transparent);
}
:slotted(.tb-x) {
  flex: none;
  border: none;
  background: none;
  cursor: pointer;
  color: inherit;
  opacity: 0.6;
  font-size: 13px;
  min-width: 26px;
  min-height: 26px;
  padding: 2px 4px;
}
:slotted(.tb-x:hover) {
  opacity: 1;
}
:slotted(.tb-cta:focus-visible),
:slotted(.tb-ghost:focus-visible),
:slotted(.tb-x:focus-visible) {
  outline: 2px solid currentColor;
  outline-offset: 2px;
}

@media (max-width: 760px) {
  .top-banner {
    padding: 8px 14px;
    font-size: 12.5px;
  }
}
</style>
