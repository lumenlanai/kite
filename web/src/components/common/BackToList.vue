<script setup lang="ts">
// 手机宽度上从详情回到左栏列表的按钮；宽屏不显示（styles/workbench.css 的 .wb-back）。
import { t } from '../../i18n'
</script>

<template>
  <button type="button" class="wb-btn wb-back" data-testid="back-to-list" :aria-label="t('common.backToList')" :title="t('common.backToList')">
    <span class="wb-ico" style="--src: url(/icons/wb/chev-left.svg)" aria-hidden="true"></span>
  </button>
</template>
