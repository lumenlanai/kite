<script setup lang="ts">
// 智能体在动手之间写下的过程说明（终端里能看到的那几段）：按记录里的位置原样放在命令之间，比回复淡、比命令组重（回复正文与命令组标题都是 13.5px，所以层级靠墨色拉开：说明的墨色取 --ink 与 --ink-2 之间，回复用 --ink，命令组标题用 --ink-2）——
// 视觉层级是 回复 > 说明 > 命令组。长段默认只露前几行，点「展开」看全文；不长就不出按钮。
import { computed, nextTick, onBeforeUnmount, onMounted, ref } from 'vue'
import { locale } from '../../i18n'
import { chatMessages } from '../../i18n/chat'
import { useExpand } from './chatExpand'

// expandKey：行键（th:<id>）；展开状态记在对话页（chatExpand.ts），行被渲染窗卸下再挂回来照旧。
const props = defineProps<{ text: string; expandKey?: string }>()
const words = computed(() => chatMessages[locale.value])
const body = ref<HTMLElement | null>(null)
const open = useExpand(() => props.expandKey)
// 超出折叠高度才出按钮：按实际排版量，不按字数猜（宽窄屏、中英文折行都不同）。
const overflowing = ref(false)
let ro: ResizeObserver | null = null
function measure() {
  const el = body.value
  if (!el || open.value) return
  overflowing.value = el.scrollHeight > el.clientHeight + 1
}
onMounted(() => {
  void nextTick(measure)
  if (typeof ResizeObserver !== 'undefined' && body.value) {
    ro = new ResizeObserver(measure)
    ro.observe(body.value)
  }
})
onBeforeUnmount(() => ro?.disconnect())
</script>

<template>
  <div class="cth" data-testid="chat-thought" :data-open="open">
    <p ref="body" class="cth-body" :class="{ clamp: !open }" data-testid="chat-thought-body">{{ text }}</p>
    <button v-if="overflowing || open" type="button" class="cth-more" data-testid="chat-thought-toggle" :aria-expanded="open" @click="open = !open">
      {{ open ? words.thoughtLess : words.thoughtMore }}
    </button>
  </div>
</template>

<style scoped>
.cth { min-width: 0; margin: 4px 0; padding-left: 12px; border-left: 2px solid var(--line); color: color-mix(in srgb, var(--ink) 55%, var(--ink-2)); }
.cth-body { margin: 0; font-size: 13.5px; line-height: 1.65; white-space: pre-wrap; overflow-wrap: anywhere; }
.cth-body.clamp { display: -webkit-box; -webkit-box-orient: vertical; -webkit-line-clamp: 3; line-clamp: 3; overflow: hidden; }
.cth-more { margin: 0 0 0 -10px; padding: 6px 10px; border: 0; background: none; font: inherit; font-size: 12px; color: var(--ink-2); cursor: pointer; }
.cth-more:hover { color: var(--ink); }
.cth-more:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; border-radius: 3px; }
</style>
