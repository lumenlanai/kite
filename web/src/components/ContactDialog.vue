<script setup lang="ts">
// 联系我们 / 商务合作弹窗：顶栏用户菜单与帮助页共用同一卡片——
// 一段克制的欢迎话术（T2 笃定，反馈 / 求助 / 商务合作三类来意都接）+ 邮箱可一键复制。
// modal 范式（蒙版 + Esc 关 + 焦点收进/返回 + 尊重 prefers-reduced-motion）对齐 RecoveryModal。
import { nextTick, onBeforeUnmount, onMounted, ref } from 'vue'
import { t } from '../i18n'
import { buildProfile } from '../api/profile'

const emit = defineEmits<{ close: [] }>()

// 联系邮箱来自部署配置（运行时注入 > 部署参数）；这个部署没配就不显示邮箱那一行。
const CONTACT_EMAIL = (window.__KITE_RUNTIME__?.contactEmail ?? buildProfile().contactEmail ?? '').trim()
const copied = ref(false)
let copyTimer: ReturnType<typeof setTimeout> | undefined

async function copyEmail() {
  try {
    await navigator.clipboard.writeText(CONTACT_EMAIL)
    copied.value = true
    clearTimeout(copyTimer)
    copyTimer = setTimeout(() => (copied.value = false), 2000)
  } catch {
    // 剪贴板不可用（非安全上下文等）：邮箱文本本身 user-select: all，选中即可复制，不冒错。
  }
}

const closeBtn = ref<HTMLButtonElement | null>(null)
let previousFocus: HTMLElement | null = null

function onKeydown(e: KeyboardEvent) {
  if (e.key === 'Escape') emit('close')
}

onMounted(() => {
  previousFocus = (document.activeElement as HTMLElement) ?? null
  window.addEventListener('keydown', onKeydown)
  nextTick(() => closeBtn.value?.focus())
})
onBeforeUnmount(() => {
  window.removeEventListener('keydown', onKeydown)
  clearTimeout(copyTimer)
  previousFocus?.focus?.()
})
</script>

<template>
  <div class="ct-mask" @click.self="emit('close')">
    <div class="ct-dialog" role="dialog" aria-modal="true" :aria-label="t('contact.title')">
      <div class="ct-head">
        <span class="ct-title">{{ t('contact.title') }}</span>
        <button
          ref="closeBtn"
          type="button"
          class="ct-x"
          :title="t('common.close')"
          :aria-label="t('common.close')"
          @click="emit('close')"
        >
          ×
        </button>
      </div>

      <p class="ct-lead">{{ t('contact.lead') }}</p>
      <p class="ct-biz">{{ t('contact.biz') }}</p>

      <div v-if="CONTACT_EMAIL" class="ct-mail-row">
        <code class="ct-mail" data-testid="contact-email">{{ CONTACT_EMAIL }}</code>
        <button type="button" class="ct-copy" data-testid="contact-copy" @click="copyEmail">
          {{ copied ? t('onboard.copied') : t('onboard.copy') }}
        </button>
      </div>
      <p class="ct-note">{{ t('contact.reply') }}</p>
    </div>
  </div>
</template>

<style scoped>
.ct-mask {
  position: fixed;
  inset: 0;
  background: rgba(var(--mask-rgb), 0.4);
  display: flex;
  align-items: center;
  justify-content: center;
  z-index: var(--z-confirm);
  padding: 20px;
  animation: ct-fade 0.14s ease;
}
.ct-dialog {
  width: min(420px, 92vw);
  background: var(--paper-2);
  border: 1px solid var(--line);
  border-radius: 14px;
  padding: 20px 22px;
  box-shadow: 0 24px 60px -16px rgba(var(--shadow-rgb), 0.4);
}
@keyframes ct-fade {
  from {
    opacity: 0;
  }
  to {
    opacity: 1;
  }
}
@media (prefers-reduced-motion: reduce) {
  .ct-mask {
    animation: none;
  }
}

.ct-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  margin-bottom: 12px;
}
.ct-title {
  font-size: 15px;
  font-weight: 600;
  color: var(--ink);
}
.ct-x {
  flex: none;
  width: 26px;
  height: 26px;
  border: none;
  background: none;
  color: var(--ink-faint);
  font-size: 19px;
  line-height: 1;
  cursor: pointer;
  border-radius: 7px;
  display: inline-flex;
  align-items: center;
  justify-content: center;
}
.ct-x:hover {
  background: var(--paper-3);
  color: var(--ink-2);
}

.ct-lead,
.ct-biz {
  margin: 0 0 8px;
  font-size: 13px;
  color: var(--ink-2);
  line-height: 1.65;
}

.ct-mail-row {
  display: flex;
  align-items: center;
  gap: 8px;
  margin: 12px 0 6px;
}
.ct-mail {
  font-family: var(--mono);
  font-size: 13px;
  color: var(--ink);
  background: var(--paper-3);
  border: 1px solid var(--line);
  border-radius: 7px;
  padding: 6px 10px;
  user-select: all;
}
.ct-copy {
  font-size: 12.5px;
  font-family: inherit;
  padding: 6px 12px;
  border: 1px solid var(--azure-soft);
  border-radius: 7px;
  background: var(--paper-2);
  color: var(--azure);
  cursor: pointer;
}
.ct-copy:hover {
  background: var(--azure-wash);
}
.ct-note {
  margin: 0;
  font-size: 11.5px;
  color: var(--ink-faint);
  line-height: 1.55;
}
</style>
