<script setup lang="ts">
// 一行末尾的 ⋯：浮在页面上，不挤动行。上下键移动，Esc 收起并把焦点还给按钮。
import { nextTick, onBeforeUnmount, ref } from 'vue'
import more from '../icons/more.svg'

defineProps<{ label: string; /** 测试标识的前缀 */ name: string; items: { id: string; label: string; bad?: boolean; disabled?: boolean; run: () => void }[] }>()

const button = ref<HTMLButtonElement>()
const list = ref<HTMLElement>()
const place = ref<Record<string, string> | null>(null)
const outside = (event: Event) => { if (!list.value?.contains(event.target as Node) && !button.value?.contains(event.target as Node)) close() }
function close() {
  place.value = null
  removeEventListener('pointerdown', outside, true)
  removeEventListener('scroll', close, true)
  removeEventListener('resize', close)
}
onBeforeUnmount(close)
async function toggle() {
  if (place.value) return close()
  const box = button.value!.getBoundingClientRect()
  const up = innerHeight - box.bottom < 130
  place.value = { right: `${document.documentElement.clientWidth - box.right}px`, ...(up ? { bottom: `${innerHeight - box.top + 4}px` } : { top: `${box.bottom + 4}px` }) }
  addEventListener('pointerdown', outside, true)
  addEventListener('scroll', close, true)
  addEventListener('resize', close)
  await nextTick()
  list.value?.querySelector<HTMLElement>('button:not(:disabled)')?.focus()
}
function choose(run: () => void) {
  close()
  button.value?.focus()
  run()
}
function onKey(event: KeyboardEvent) {
  const items = [...list.value!.querySelectorAll<HTMLButtonElement>('button:not(:disabled)')]
  const step = { ArrowDown: 1, ArrowUp: -1 }[event.key]
  if (step) items[(items.indexOf(document.activeElement as HTMLButtonElement) + step + items.length) % items.length].focus()
  else if (event.key === 'Escape') { close(); button.value?.focus() } else if (event.key === 'Tab') return close()
  else return
  event.preventDefault()
}
</script>

<template>
  <button ref="button" type="button" class="rm-more" aria-haspopup="menu" :aria-expanded="!!place" :aria-label="label" :data-testid="`${name}-more`" @click="toggle"><i class="k-ico" :style="{ '--src': `url(&quot;${more}&quot;)` }" aria-hidden="true" /></button>
  <div v-if="place" ref="list" class="rm-menu" role="menu" :style="place" @keydown="onKey">
    <button v-for="item in items" :key="item.id" type="button" role="menuitem" :class="{ 'is-bad': item.bad }" :disabled="item.disabled" :data-testid="`${name}-menu-${item.id}`" @click="choose(item.run)">{{ item.label }}</button>
  </div>
</template>

<style scoped>
.rm-more { display: grid; place-items: center; width: 28px; height: 28px; padding: 0; border: 0; border-radius: 7px; background: none; color: var(--k-text-3); cursor: pointer; }
.rm-more:hover { background: var(--k-line-2); color: var(--k-text); }
.rm-menu { position: fixed; z-index: 5; display: grid; min-width: 120px; padding: 5px; border: var(--k-bw) solid var(--k-line); border-radius: 10px; background: var(--k-surface); box-shadow: var(--k-shadow-lg); }
.rm-menu button { min-height: 32px; padding: 0 10px; border: 0; border-radius: 7px; background: none; color: var(--k-text); font-size: 13px; text-align: left; cursor: pointer; }
.rm-menu button:hover:not(:disabled), .rm-menu button:focus-visible { background: var(--k-accent-bg); }
.rm-menu button:disabled { color: var(--k-text-3); cursor: default; }
.rm-menu .is-bad { color: var(--k-bad); }
</style>
