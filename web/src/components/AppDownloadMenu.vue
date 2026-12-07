<script setup lang="ts">
// 顶栏靠右的手机应用下载入口。
//
// 为什么它该在这儿：用户在网页上把活派出去之后，「有人在等你回复」这类需要他本人在场的
// 时刻，恰恰发生在他离开电脑之后——而那正是手机应用存在的理由。此前云鸢网页上没有任何一处
// 能让用户拿到手机端。
//
// 🔴 顶栏是寸土之地。两个二维码摆上去就是两块 90px 见方的东西，窄屏必然把既有元素挤掉。
// 所以顶栏只出一个文字 pill，二维码在浮层里——入口仍在顶栏靠右，占地却和「语言」那个
// 下拉一样大。
//
// 二维码由 QrCode.vue 按当前配置**实时生成**（<img :src>，不内联 SVG）：地址走运行时配置，
// 预生成的静态图会在配置被覆盖时指向错的地方，而那种错法是看不出来的。
import { ref, computed } from 'vue'
import { t } from '../i18n'
import { config } from '../api/config'
import QrCode from './QrCode.vue'
import AnchoredPopover from './AnchoredPopover.vue'

const open = ref(false)
const btn = ref<HTMLElement | null>(null)

// 🔴 配置被清空的那一侧**不渲染**：一个指不到任何地方的二维码比没有更糟——
// 用户会扫，然后什么都没发生，而他不会怀疑是配置的事。
// 两侧都没有时连顶栏那个按钮都不出：点开是空的入口没有存在的理由。
const iosUrl = computed(() => (config.zhaoyeIosUrl ?? '').trim())
const androidUrl = computed(() => (config.zhaoyeAndroidUrl ?? '').trim())
const hasAny = computed(() => !!iosUrl.value || !!androidUrl.value)

function toggle() {
  open.value = !open.value
}

</script>

<template>
  <div v-if="hasAny" class="pill-wrap">
    <button
      ref="btn"
      type="button"
      class="pill"
      :class="{ active: open }"
      :title="t('appDownload.entry')"
      :aria-label="t('appDownload.entry')"
      data-testid="app-download-entry"
      @click="toggle"
    >
      {{ t('appDownload.short') }}<span class="ca">▾</span>
    </button>
    <AnchoredPopover :open="open" :anchor="btn" placement="bottom-end" :gap="4" :label="t('appDownload.title')" @close="open = false">
      <div class="app-menu" data-testid="app-download-menu">
        <p class="app-menu-title">{{ t('appDownload.title') }}</p>
        <p class="app-menu-sub">{{ t('appDownload.sub') }}</p>
        <div class="app-menu-codes">
          <div v-if="iosUrl" class="app-code" data-testid="app-download-ios">
            <QrCode :value="iosUrl" :size="104" />
            <a class="app-code-label" :href="iosUrl" target="_blank" rel="noopener">{{
              t('appDownload.ios')
            }}</a>
          </div>
          <div v-if="androidUrl" class="app-code" data-testid="app-download-android">
            <QrCode :value="androidUrl" :size="104" />
            <a class="app-code-label" :href="androidUrl" target="_blank" rel="noopener">{{
              t('appDownload.android')
            }}</a>
          </div>
        </div>
      </div>
    </AnchoredPopover>
  </div>
</template>

<style scoped>
/* `.pill-wrap` 的定位要在这里写一份：Topbar.vue 的 scoped 样式不会落到子组件内部的元素上。
 * 浮层本身挂到 body、由 AnchoredPopover 落位，不再占顶栏的版面（此前它是 absolute，漏了定位就把 `.top-right` 撑宽）。
 * `.pill` 的外观来自全局 kite.css，那一份是继承得到的。
 */
/* 🔴 这里**不再**写 .pill 的外观：顶栏 pill 的样子由 Topbar.vue 里
 * 那一份带 :deep() 的定义统一给出（透明底、无边框、与齿轮/信封同一套字号内边距）。
 * 下载菜单共用顶栏样式，避免重复定义让菜单在深浅主题下出现不同背景。
 * 正是因为这个组件去用了全局 kite.css 里那一份适配别处的 .pill。 */
.pill-wrap {
  position: relative;
}
.app-menu {
  padding: 6px;
  width: max-content;
  max-width: min(256px, calc(100vw - 48px));
}
.app-menu-title {
  margin: 0 0 2px;
  font-size: 13px;
  font-weight: 600;
  color: var(--ink);
}
.app-menu-sub {
  margin: 0 0 10px;
  font-size: 12px;
  line-height: 1.5;
  color: var(--ink-faint);
}
.app-menu-codes {
  display: flex;
  gap: 12px;
  /* 🔴 浮层宽度由上面那段说明文字撑到 280px 上限，而两个码只有
   * 104×2 + 12 = 220px。没有这一行，多出来的约 36px 全落在右边，两个码整体偏左
   * （owner 验收实拍：「别忘了二维码居中，现在偏左了」）。 */
  justify-content: center;
}
.app-code {
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 6px;
}
.app-code-label {
  font-size: 12px;
  color: var(--ink-soft, var(--ink-faint));
  text-decoration: none;
}
.app-code-label:hover {
  text-decoration: underline;
}
</style>
