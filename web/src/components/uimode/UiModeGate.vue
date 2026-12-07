<script setup lang="ts">
// 首次登录的「你想怎么用云鸢？」选择框：登录并同意协议之后、新手引导之前出现（App.vue 控制显隐）。
// 二选一，没有关闭按钮，Esc 与点遮罩都不关——选完才进下一步；以后可以在「设置 · 外观」里改。
// 两个选项同等分量：打开时焦点落在对话框本身，不预设偏向任何一边；第一次按 → 进右卡、← 进左卡（Tab 先到左卡），
// 回车选中；Tab 只在这两个按钮之间循环。卡片的蓝色描边 / 放大只给鼠标悬停和键盘焦点。
import { computed, nextTick, onBeforeUnmount, onMounted, ref } from 'vue'
import { storeToRefs } from 'pinia'
import { locale } from '../../i18n'
import { uiModeMessages } from '../../i18n/uiMode'
import { useUiModeStore } from '../../stores/uiMode'
import type { UiMode } from '../../api/uiPrefs'
import UiModePreview from './UiModePreview.vue'

const words = computed(() => uiModeMessages[locale.value])
const store = useUiModeStore()
const { saving, saveError } = storeToRefs(store)

const KINDS: readonly UiMode[] = ['geek', 'easy']
const buttons = ref<Record<UiMode, HTMLButtonElement | null>>({ geek: null, easy: null })
const dialogEl = ref<HTMLElement | null>(null)

const errorText = computed(() => {
  if (saveError.value === 'conflict') return words.value.saveConflict
  return saveError.value ? words.value.saveFailed : ''
})

function focusKind(kind: UiMode) {
  buttons.value[kind]?.focus()
}

// 焦点还在对话框本身（没落在任何按钮上）时：箭头按方向进卡（→ 进右卡、← 进左卡），Tab 按顺序进（Tab 第一张、Shift+Tab 最后一张）。
function stepFocus(at: number, step: number, arrow: boolean) {
  if (at < 0) {
    const toRight = arrow ? step > 0 : step < 0
    focusKind(toRight ? KINDS[KINDS.length - 1] : KINDS[0])
  } else focusKind(KINDS[(at + step + KINDS.length) % KINDS.length])
}

function onKeydown(e: KeyboardEvent) {
  const at = KINDS.findIndex((k) => buttons.value[k] === document.activeElement)
  if (e.key === 'ArrowRight' || e.key === 'ArrowLeft') {
    e.preventDefault()
    stepFocus(at, e.key === 'ArrowRight' ? 1 : -1, true)
  } else if (e.key === 'Home' || e.key === 'End') {
    e.preventDefault()
    focusKind(e.key === 'Home' ? KINDS[0] : KINDS[KINDS.length - 1])
  } else if (e.key === 'Enter') {
    // 回车选中当前聚焦的那张卡；自己处理并拦下默认行为，免得浏览器再补发一次点击。
    if (at >= 0) {
      e.preventDefault()
      void pick(KINDS[at])
    }
  } else if (e.key === 'Tab') {
    // 焦点只在两个按钮之间转，不漏到后面的页面上。
    e.preventDefault()
    stepFocus(at, e.shiftKey ? -1 : 1, false)
  }
}

// Esc 在这一层什么都不做，也不让它传给后面的页面（别的弹层、快捷键）。
function swallowEscape(e: KeyboardEvent) {
  if (e.key !== 'Escape') return
  e.preventDefault()
  e.stopPropagation()
}

onMounted(() => {
  window.addEventListener('keydown', swallowEscape, true)
  void nextTick(() => dialogEl.value?.focus())
})
onBeforeUnmount(() => window.removeEventListener('keydown', swallowEscape, true))

async function pick(kind: UiMode) {
  await store.choose(kind)
}
</script>

<template>
  <div class="uim-mask" data-testid="uimode-gate">
    <div
      ref="dialogEl"
      class="uim-card-wrap"
      tabindex="-1"
      role="dialog"
      aria-modal="true"
      aria-labelledby="uim-title"
      @keydown="onKeydown"
    >
      <h2 id="uim-title" class="uim-title">{{ words.gateTitle }}</h2>

      <div class="uim-cards">
        <section
          v-for="kind in KINDS"
          :key="kind"
          class="uim-card"
          :data-kind="kind"
          :data-testid="`uimode-card-${kind}`"
        >
          <UiModePreview :kind="kind" />
          <h3 class="uim-name">{{ kind === 'geek' ? words.geekName : words.easyName }}</h3>
          <ul class="uim-points">
            <li>{{ kind === 'geek' ? words.geekP1 : words.easyP1 }}</li>
            <li>{{ kind === 'geek' ? words.geekP2 : words.easyP2 }}</li>
            <li>{{ kind === 'geek' ? words.geekP3 : words.easyP3 }}</li>
          </ul>
          <button
            :ref="(el) => (buttons[kind] = el as HTMLButtonElement | null)"
            type="button"
            class="uim-pick"
            :data-testid="`uimode-pick-${kind}`"
            :disabled="saving"
            @click="pick(kind)"
          >
            {{ saving ? words.saving : kind === 'geek' ? words.pickGeek : words.pickEasy }}
          </button>
        </section>
      </div>

      <p v-if="errorText" class="uim-err" role="alert" data-testid="uimode-error">{{ errorText }}</p>
      <p class="uim-foot">{{ words.gateFoot }}</p>
    </div>
  </div>
</template>

<style scoped>
.uim-mask {
  position: fixed;
  inset: 0;
  z-index: var(--z-gate);
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 20px;
  background: rgba(var(--mask-rgb), 0.5);
}
.uim-card-wrap {
  box-sizing: border-box;
  width: min(880px, 100%);
  max-height: calc(100vh - 40px);
  overflow-y: auto;
  padding: 26px 26px 20px;
  background: var(--paper-2);
  border: 1px solid var(--line);
  border-top: 2px solid var(--azure);
  border-radius: 14px;
  box-shadow: 0 24px 60px -16px rgba(var(--shadow-rgb), 0.4);
}
.uim-card-wrap:focus {
  outline: none;
}
.uim-title {
  margin: 0;
  text-align: center;
  font-size: 19px;
  font-weight: 600;
  color: var(--ink);
  text-wrap: balance;
}
.uim-cards {
  display: grid;
  grid-template-columns: 1fr 1fr;
  gap: 18px;
  margin-top: 20px;
}
.uim-card {
  display: flex;
  flex-direction: column;
  min-width: 0;
  padding: 12px;
  border: 1px solid var(--line);
  border-radius: 12px;
  background: var(--paper-2);
  transition:
    transform 0.18s ease-out,
    border-color 0.18s ease-out;
}
.uim-card:is(:hover, :has(:focus-visible)) {
  transform: scale(1.02);
  border-color: var(--azure);
}
.uim-name {
  margin: 14px 0 0;
  font-size: 15px;
  font-weight: 600;
  color: var(--ink);
}
.uim-points {
  flex: 1;
  margin: 8px 0 0;
  padding: 0;
  list-style: none;
  font-size: 13px;
  line-height: 1.65;
  color: var(--ink-2);
}
.uim-points li {
  position: relative;
  padding-left: 14px;
  text-wrap: pretty;
}
.uim-points li::before {
  content: '';
  position: absolute;
  left: 3px;
  top: 0.72em;
  width: 4px;
  height: 4px;
  border-radius: 50%;
  background: var(--azure-soft);
}
.uim-pick {
  margin-top: 14px;
  width: 100%;
  /* 为移动端保留足够的触控区域。 */
  min-height: 44px;
  border-radius: 10px;
  border: 1px solid var(--azure);
  background: var(--azure);
  color: var(--on-accent);
  font-family: inherit;
  font-size: 14px;
  font-weight: 600;
  cursor: pointer;
}
.uim-pick:hover:not(:disabled),
.uim-pick:focus-visible {
  background: var(--azure-strong);
}
.uim-pick:focus-visible {
  outline: 2px solid var(--azure);
  outline-offset: 2px;
}
.uim-pick:disabled {
  opacity: 0.6;
  cursor: default;
}
.uim-err {
  margin: 14px 0 0;
  padding: 8px 11px;
  font-size: 12.5px;
  color: var(--vermilion);
  background: var(--verm-wash);
  border-radius: 8px;
  text-align: center;
}
.uim-foot {
  margin: 16px 0 0;
  text-align: center;
  font-size: 12.5px;
  color: var(--ink-faint);
  text-wrap: balance;
}

@media (max-width: 760px) {
  .uim-cards {
    grid-template-columns: 1fr;
  }
}
@media (prefers-reduced-motion: reduce) {
  .uim-card {
    transition: none;
  }
  .uim-card:is(:hover, :has(:focus-visible)) {
    transform: none;
  }
}
</style>
