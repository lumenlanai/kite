<script setup lang="ts">
// 自定义右键菜单（#4 / P12 WS-4）：受控 open + x/y 坐标 + 菜单项数组。
// 落位（贴鼠标点、视口边缘收敛）、点空白 / Esc / 滚动 / 改窗口大小即关，全在 AnchoredPopover（以点为锚），这里只放一列菜单项。
import { computed } from 'vue'
import AnchoredPopover from './AnchoredPopover.vue'

export interface MenuItem {
  label: string
  danger?: boolean
  disabled?: boolean
  /** 置灰时写在文字下面的一行原因（同时作为悬停说明）。 */
  hint?: string
  onClick: () => void
}

const props = defineProps<{ open: boolean; x: number; y: number; items: MenuItem[] }>()
const emit = defineEmits<{ (e: 'close'): void }>()

const point = computed(() => ({ x: props.x, y: props.y }))

function onItem(item: MenuItem) {
  if (item.disabled) return
  item.onClick()
  emit('close')
}
</script>

<template>
  <!-- 焦点不进菜单、关了也不还给任何元素：右键菜单没有锚点按钮，鼠标选完就走。 -->
  <AnchoredPopover :open="open" :anchor="null" :point="point" role="menu" initial-focus="none" :restore-focus="false" @close="emit('close')">
    <div class="ctx-menu">
      <button
        v-for="(item, i) in items"
        :key="i"
        class="ctx-item"
        :class="{ danger: item.danger, disabled: item.disabled }"
        :disabled="item.disabled"
        :title="item.hint"
        @click="onItem(item)"
      >
        {{ item.label }}
        <small v-if="item.hint" class="ctx-hint" data-testid="ctx-hint">{{ item.hint }}</small>
      </button>
    </div>
  </AnchoredPopover>
</template>

<style scoped>
.ctx-menu {
  min-width: 150px;
  display: flex;
  flex-direction: column;
  gap: 1px;
}
.ctx-item {
  text-align: left;
  font-family: inherit;
  font-size: 13px;
  color: var(--ink);
  background: none;
  border: none;
  border-radius: 6px;
  padding: 7px 11px;
  cursor: pointer;
}
.ctx-item:hover {
  background: var(--paper-3);
}
.ctx-item.danger {
  color: var(--vermilion);
}
.ctx-item.disabled {
  color: var(--ink-faint);
  cursor: not-allowed;
}
.ctx-item.disabled:hover {
  background: none;
}
.ctx-hint {
  display: block;
  max-width: 220px;
  margin-top: 2px;
  font-size: 11.5px;
  line-height: 1.5;
  color: var(--ink-faint);
  white-space: normal;
}
</style>
