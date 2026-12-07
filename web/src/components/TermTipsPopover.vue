<script setup lang="ts">
// 终端使用小技巧 popover：终端工具栏「小技巧」入口——默认收起、绝不自动弹（不打扰红线）。
// 点开列真实已上线能力的自助指引（残影→重绘 / 跨机器调用 / 文件 @ 引用 / 栅格同屏）；条目 = i18n 单一来源，
// 只写当前形态为真的能力（诚实红线，不写规划中特性）。SVG 走独立 TipsIcon 组件（禁内联）。
import { ref } from 'vue'
import { t } from '../i18n'
import type { MessageKey } from '../i18n'
import TipsIcon from './icons/TipsIcon.vue'
import AnchoredPopover from './AnchoredPopover.vue'

const open = ref(false)
const btn = ref<HTMLElement | null>(null)

// 技巧清单（i18n key 驱动；每条 title + desc）。演进只改 i18n。
const tips: { key: string; title: MessageKey; desc: MessageKey }[] = [
  { key: 'ghost', title: 'term.tips.ghost.title', desc: 'term.tips.ghost.desc' },
  { key: 'crossMachine', title: 'term.tips.crossMachine.title', desc: 'term.tips.crossMachine.desc' },
  { key: 'fileRef', title: 'term.tips.fileRef.title', desc: 'term.tips.fileRef.desc' },
]

function toggle() {
  open.value = !open.value
}
function close() {
  open.value = false
}
</script>

<template>
  <div class="term-tips">
    <button
      ref="btn"
      type="button"
      class="tsc-btn tips-btn"
      :class="{ on: open }"
      :title="t('term.tips.entry')"
      :aria-label="t('term.tips.entry')"
      :aria-expanded="open"
      data-testid="term-tips-btn"
      @click="toggle"
    >
      <TipsIcon :size="14" />
    </button>
    <AnchoredPopover :open="open" :anchor="btn" placement="top-end" :width="288" :label="t('term.tips.title')" testid="term-tips-pop" @close="close">
      <div class="tips-pop">
        <div class="tips-head">{{ t('term.tips.title') }}</div>
        <ul class="tips-list">
          <li v-for="tip in tips" :key="tip.key" class="tips-item" :data-testid="`term-tip-${tip.key}`">
            <div class="tips-item-title">{{ t(tip.title) }}</div>
            <div class="tips-item-desc">{{ t(tip.desc) }}</div>
          </li>
        </ul>
      </div>
    </AnchoredPopover>
  </div>
</template>

<style scoped>
.term-tips {
  position: relative;
  display: inline-flex;
}
.tips-btn {
  display: inline-flex;
  align-items: center;
  justify-content: center;
}
.tips-btn.on {
  color: var(--azure);
  border-color: var(--azure);
}
.tips-pop {
  padding: 4px 6px;
}
.tips-head {
  font-size: 12px;
  font-weight: 600;
  color: var(--ink);
  margin-bottom: 8px;
}
.tips-list {
  list-style: none;
  margin: 0;
  padding: 0;
  display: flex;
  flex-direction: column;
  gap: 9px;
}
.tips-item-title {
  font-size: 12px;
  font-weight: 600;
  color: var(--ink);
  margin-bottom: 2px;
}
.tips-item-desc {
  font-size: 11.5px;
  line-height: 1.5;
  color: var(--ink-2);
}
</style>
