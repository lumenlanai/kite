<script setup lang="ts">
// 「进入邮件应用 / 文档应用 / 项目管理应用 / 验收应用 / 密钥保管应用」：每个工作台模块右上角跳到对应生态产品的独立页面，
// 新标签页打开；生态内登录一次即互通，不再要求登录。
// label：换掉默认的「进入{name}」（如空态里「去密钥保管应用连接」）；primary：作页面主操作时用实心蓝（同 wb-btn primary）。
// 没有地址（开发构建没配这个产品）就不出这个按钮，不给一个指回当前页的空链接。
import { t } from '../i18n'

defineProps<{ name: string; href: string; label?: string; primary?: boolean }>()
</script>

<template>
  <a v-if="href" class="eco-jump" :class="{ primary }" :href="href" target="_blank" rel="noopener" data-testid="eco-jump">
    {{ label || t('eco.enter', { name }) }}<i class="wb-ico" style="--src: url(/icons/wb/external.svg)" aria-hidden="true"></i>
  </a>
</template>

<style scoped>
.eco-jump {
  display: inline-flex; align-items: center; gap: 6px; padding: 6px 12px; border-radius: 8px;
  border: 1px solid var(--line); background: var(--paper-2); color: var(--ink-2); font-size: 12.5px; text-decoration: none;
  transition: border-color .18s, color .18s, box-shadow .18s;
}
.eco-jump .wb-ico { width: 12px; height: 12px; transition: transform .28s cubic-bezier(.34,1.56,.64,1); }
.eco-jump:hover { border-color: var(--azure); color: var(--azure); box-shadow: 0 0 0 3px var(--azure-wash); }
.eco-jump:hover .wb-ico { transform: translate(2px, -2px); }
.eco-jump.primary { background: var(--azure); border-color: var(--azure); color: var(--on-accent); font-weight: 600; }
.eco-jump.primary:hover { background: var(--azure-strong); color: var(--on-accent); }
</style>
