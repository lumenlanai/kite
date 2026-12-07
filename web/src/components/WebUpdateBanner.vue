<script setup lang="ts">
// 「云鸢已更新」提示条（挂 App.vue 桌面 Topbar 下，与订阅横幅同一位置；外壳与高度记账是公共的 TopBanner）。
//   · 可更新（网页比线上版本旧、但仍兼容）：蓝色提示，可关闭，关闭后这一版本不再提示
//   · 必须刷新（网页比最低兼容版本还旧）：琥珀色常驻，不可关闭
// 不自动刷新——用户可能正在输入。点「刷新」时若页面里有还没发送的内容，先让用户确认一次。
import { ref, watch } from 'vue'
import { storeToRefs } from 'pinia'
import { t } from '../i18n'
import { useWebVersionStore } from '../stores/webVersion'
import TopBanner from './TopBanner.vue'

const store = useWebVersionStore()
const { status, visible } = storeToRefs(store)

const confirming = ref(false)

// 页面里是否有用户敲了一半的内容：能编辑文字的地方里有字，就算。
// 不算草稿：终端自己的输入框（xterm 辅助输入，是按键通道）、只读 / 禁用的、搜索框与筛选框（字敲在那里不会丢活）、
// 带 data-no-draft 的。contenteditable 的三种写法都认（空串、true、plaintext-only）。
const EDITABLE =
  'textarea, input:not([type]), input[type="text"], [contenteditable=""], [contenteditable="true"], [contenteditable="plaintext-only"]'
const NOT_A_DRAFT =
  '.xterm-helper-textarea, input[type="search"], [role="searchbox"], [role="search"] *, [data-no-draft], [data-no-draft] *'

function hasUnsentInput(): boolean {
  for (const n of document.querySelectorAll<HTMLElement>(EDITABLE)) {
    if (n.matches(NOT_A_DRAFT)) continue
    if (n.hasAttribute('readonly') || n.hasAttribute('disabled')) continue
    const v = n instanceof HTMLInputElement || n instanceof HTMLTextAreaElement ? n.value : (n.textContent ?? '')
    if (v.trim()) return true
  }
  return false
}

function reload() {
  window.location.reload()
}
function onRefresh() {
  if (hasUnsentInput()) {
    confirming.value = true
    return
  }
  reload()
}
function onDismiss() {
  confirming.value = false
  store.dismiss()
}

watch(visible, (v) => {
  if (!v) confirming.value = false
})
</script>

<template>
  <TopBanner v-if="visible" ledger="webUpdate" :tone="status === 'required' ? 'warn' : 'info'" class="wu-banner" :class="status" :data-update="status">
    <template v-if="confirming">
      <span class="wu-msg tb-msg" data-wu="unsent">{{ t('webUpdate.unsentTitle') }}</span>
    </template>
    <template v-else>
      <span class="wu-msg tb-msg" data-wu="message">{{ t('webUpdate.message') }}</span>
      <span v-if="status === 'required'" class="wu-sub tb-sub" data-wu="sub">{{ t('webUpdate.messageRequired') }}</span>
    </template>
    <template #actions>
      <template v-if="confirming">
        <button type="button" class="wu-cta tb-cta" data-wu="confirm" @click="reload">{{ t('webUpdate.refreshAnyway') }}</button>
        <button type="button" class="wu-ghost tb-ghost" data-wu="cancel" @click="confirming = false">{{ t('webUpdate.notNow') }}</button>
      </template>
      <template v-else>
        <button type="button" class="wu-cta tb-cta" data-wu="refresh" @click="onRefresh">{{ t('webUpdate.refresh') }}</button>
        <button
          v-if="status === 'updatable'"
          type="button"
          class="wu-x tb-x"
          data-wu="dismiss"
          :aria-label="t('webUpdate.dismiss')"
          :title="t('webUpdate.dismiss')"
          @click="onDismiss"
        >
          ✕
        </button>
      </template>
    </template>
  </TopBanner>
</template>
