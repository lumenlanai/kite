<script setup lang="ts">
// 受限能力诚实降级卡：全局单挂一次（App.vue 顶层，不在任何
// transform 祖先内——保 position:fixed 不退化飘走，design-spec a / WS-4）。由 useBrowserGuard 的全局
// hint 驱动：内嵌壳里点了受限动作（下载 / 装机 / 录音 / 登录）即点亮。
//
// 诚实出口（红线 G1，绝不静默失败）：
//   · 微信内（X5 / WKWebView 无法编程跳出系统浏览器）→ 引导「右上角 ··· → 在浏览器打开」+「复制链接」兜底。
//   · 其它内嵌壳 → 先试 window.open，失败再回落复制链接。
//   · 始终给「复制链接」，关闭后回原页（动作未执行、状态不变）。
import { computed, ref } from 'vue'
import { useBrowserGuard, type GuardKind } from '../composables/useBrowserGuard'
import { isWechat } from '../util/ua'
import { t } from '../i18n'
import type { MessageKey } from '../i18n'

const { hint, close } = useBrowserGuard()

const kind = computed<GuardKind>(() => hint.value?.kind ?? 'download')
const inWechat = computed(() => isWechat())

// 显式构造 key（四个 kind 都有 zh/en 对应 → 转 MessageKey 安全），避免模板里裸模板字面量被 vue-tsc 拓宽成 string。
const titleKey = computed<MessageKey>(() => `browserOnly.${kind.value}.title` as MessageKey)
const bodyKey = computed<MessageKey>(() => `browserOnly.${kind.value}.body` as MessageKey)

const copied = ref(false)
let copyTimer: ReturnType<typeof setTimeout> | null = null

function currentLink(): string {
  return typeof location !== 'undefined' ? location.href : ''
}

function copyLink() {
  const link = currentLink()
  if (typeof navigator !== 'undefined' && navigator.clipboard) {
    void navigator.clipboard.writeText(link)
  }
  copied.value = true
  if (copyTimer) clearTimeout(copyTimer)
  copyTimer = setTimeout(() => (copied.value = false), 1600)
}

// 「在浏览器打开」：非微信内嵌壳尝试 window.open，失败回落复制链接；微信内无法编程跳出 → 直接复制链接兜底。
function openInBrowser() {
  if (inWechat.value) {
    copyLink()
    return
  }
  try {
    const w = window.open(currentLink(), '_blank')
    if (!w) copyLink()
  } catch {
    copyLink()
  }
}
</script>

<template>
  <div v-if="hint" class="bo-mask" @click.self="close">
    <div class="bo-card" role="dialog" aria-modal="true">
      <div class="bo-title">{{ t(titleKey) }}</div>
      <p class="bo-body">{{ t(bodyKey) }}</p>
      <!-- 微信内：无法编程跳出，给「右上角 ··· 在浏览器打开」引导。 -->
      <p v-if="inWechat" class="bo-guide">{{ t('browserOnly.openInBrowser') }}</p>
      <div class="bo-acts">
        <button v-if="!inWechat" type="button" class="bo-btn primary" @click="openInBrowser">
          {{ t('browserOnly.openBtn') }}
        </button>
        <button type="button" class="bo-btn" @click="copyLink">
          {{ copied ? t('browserOnly.copied') : t('browserOnly.copyLink') }}
        </button>
        <button type="button" class="bo-btn ghost" @click="close">{{ t('common.close') }}</button>
      </div>
    </div>
  </div>
</template>

<style scoped>
/* 蒙版 + 居中卡（复用 kite.css 设计变量）。position:fixed 须在无 transform 祖先内（挂 App 顶层即满足）。 */
.bo-mask {
  position: fixed;
  inset: 0;
  z-index: 130;
  background: rgba(var(--mask-rgb), 0.4);
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 20px;
  /* 安全区：底部刘海/小白条不遮住卡片。 */
  padding-bottom: max(20px, env(safe-area-inset-bottom, 20px));
}
.bo-card {
  width: min(380px, 92vw);
  background: var(--paper-2);
  color: var(--ink);
  border: 1px solid var(--line);
  border-radius: 14px;
  padding: 22px 24px;
  box-shadow: 0 18px 48px rgba(var(--shadow-rgb), 0.22);
}
.bo-title {
  font-size: 16px;
  font-weight: 600;
  color: var(--ink);
  margin-bottom: 10px;
}
.bo-body {
  font-size: 13.5px;
  color: var(--ink-2);
  line-height: 1.6;
  margin: 0 0 12px;
}
.bo-guide {
  font-size: 12.5px;
  color: var(--azure);
  background: var(--azure-wash);
  border: 1px solid var(--azure-soft);
  border-radius: 8px;
  padding: 8px 11px;
  line-height: 1.55;
  margin: 0 0 14px;
}
.bo-acts {
  display: flex;
  flex-wrap: wrap;
  justify-content: flex-end;
  gap: 9px;
}
.bo-btn {
  /* 触控热区 ≥40px 高（移动可点）。 */
  min-height: 40px;
  padding: 8px 16px;
  border-radius: 9px;
  border: 1px solid var(--line);
  background: var(--paper-2);
  color: var(--ink-2);
  font-size: 13.5px;
  font-family: inherit;
  cursor: pointer;
}
.bo-btn.primary {
  background: var(--azure);
  border-color: var(--azure);
  color: var(--on-accent);
}
.bo-btn.primary:hover {
  background: var(--azure-strong);
}
.bo-btn.ghost:hover {
  background: var(--paper-3);
}
</style>
