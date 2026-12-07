<script setup lang="ts">
// 锚点式弹出菜单：行内「⋯」更多操作的公共件。落位、收起（点外面 / Esc / 滚动 / 改窗口大小 / Tab 移出）、焦点进出
// 全在 AnchoredPopover，这里只是它的一种内容：一列菜单项，↑↓ Home End 在可用项之间移动焦点。
import { ref } from 'vue'
import AnchoredPopover from './AnchoredPopover.vue'
import type { MenuItem } from './ContextMenu.vue'

export interface PopupMenuItem extends MenuItem {
  testid?: string
  /** 可选：项前的小图标（public/ 下独立 SVG 的地址）。不给就是原来的纯文字项。 */
  icon?: string
  /** 可选：在这一项上方画一道分隔线。 */
  separatorBefore?: boolean
}

defineProps<{ open: boolean; anchor: HTMLElement | null; items: PopupMenuItem[]; label?: string; testid?: string }>()
const emit = defineEmits<{ (e: 'close'): void }>()

const menuEl = ref<HTMLElement | null>(null)

const enabledItems = () => Array.from(menuEl.value?.querySelectorAll<HTMLButtonElement>('[role="menuitem"]:not(:disabled)') ?? [])

function focusItem(i: number) {
  const list = enabledItems()
  if (list.length) list[(i + list.length) % list.length].focus({ preventScroll: true })
}

function onItem(item: PopupMenuItem) {
  if (item.disabled) return
  emit('close')
  item.onClick()
}

function onMenuKey(e: KeyboardEvent) {
  const list = enabledItems()
  const at = list.indexOf(document.activeElement as HTMLButtonElement)
  if (e.key === 'ArrowDown') focusItem(at + 1)
  else if (e.key === 'ArrowUp') focusItem(at < 0 ? -1 : at - 1)
  else if (e.key === 'Home') focusItem(0)
  else if (e.key === 'End') focusItem(-1)
  else if (e.key === 'Tab') return emit('close')
  else return
  e.preventDefault()
}
</script>

<template>
  <AnchoredPopover :open="open" :anchor="anchor" placement="bottom-end" :gap="4" role="menu" :label="label" :testid="testid" @close="emit('close')">
    <div ref="menuEl" class="pm-menu" @keydown="onMenuKey">
      <template v-for="(item, i) in items" :key="i">
        <div v-if="item.separatorBefore" class="pm-sep" role="separator"></div>
        <button
          type="button"
          role="menuitem"
          class="pm-item"
          :class="{ danger: item.danger, 'has-ic': !!item.icon }"
          :disabled="item.disabled"
          :data-testid="item.testid"
          @click="onItem(item)"
        >
          <img v-if="item.icon" :src="item.icon" alt="" class="pm-ic" />
          {{ item.label }}
        </button>
      </template>
    </div>
  </AnchoredPopover>
</template>

<style scoped>
.pm-menu {
  display: grid;
  min-width: 120px;
}
.pm-item {
  padding: 6px 10px;
  border: 0;
  border-radius: 6px;
  background: none;
  color: var(--ink);
  font: inherit;
  font-size: 12.5px;
  text-align: left;
  cursor: pointer;
  white-space: nowrap;
}
.pm-item:hover:not(:disabled),
.pm-item:focus-visible {
  background: var(--paper-3);
  outline: none;
}
.pm-item:disabled {
  color: var(--ink-faint);
  cursor: default;
}
.pm-item.danger {
  color: var(--verm-ink);
}
/* 以下只在调用方给了 icon / separatorBefore 时出现；不给时外观与原来一致。 */
.pm-item.has-ic {
  display: flex;
  align-items: center;
  gap: 8px;
}
.pm-ic {
  flex: none;
  width: 16px;
  height: 16px;
  max-width: none;
  opacity: 0.8;
}
.pm-item:disabled .pm-ic {
  opacity: 0.45;
}
.pm-sep {
  height: 1px;
  margin: 4px 6px;
  background: var(--line);
}
</style>
