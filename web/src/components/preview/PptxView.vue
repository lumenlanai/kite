<script setup lang="ts">
// pptx 单页翻看：一次一页、适应宽度；上一页 / 第 n / N 页 / 下一页，
// 键盘 ←/→、PageUp/PageDown，窄屏左右滑动。先剥包里的外链（解压上限交给库自带的推荐值），
// 每画好一页清理一次 DOM、接管超链接。只在打开 pptx 时由 FilePreview 动态加载。
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { interceptLinks, prepareOoxml, sanitizeRendered } from '../../util/ooxmlSanitize'
import { isEditableTarget } from '../../util/clipboard'
import { openDeck, type SlideDeck } from './adapters/pptx'
import { t } from '../../i18n'

const props = defineProps<{ bytes: Uint8Array }>()
const emit = defineEmits<{ ready: []; failed: [unknown] }>()

const stage = ref<HTMLElement | null>(null)
const index = ref(0)
const count = ref(0)
const busy = ref(false)
let deck: SlideDeck | null = null
let unhook: (() => void) | null = null
let gone = false

const position = computed(() => t('preview.slides.position', { n: index.value + 1, total: count.value }))

async function go(to: number) {
  if (!deck || busy.value) return
  const next = Math.min(Math.max(0, to), count.value - 1)
  if (next === index.value) return
  busy.value = true
  try {
    await deck.go(next)
    index.value = deck.current()
  } finally {
    busy.value = false
  }
}
const prev = () => go(index.value - 1)
const next = () => go(index.value + 1)

function onKeydown(e: KeyboardEvent) {
  if (!deck || e.altKey || e.ctrlKey || e.metaKey || isEditableTarget(e.target)) return
  if (e.key === 'ArrowLeft' || e.key === 'PageUp') { e.preventDefault(); void prev() }
  else if (e.key === 'ArrowRight' || e.key === 'PageDown') { e.preventDefault(); void next() }
}

// 窄屏左右滑动翻页：横向位移超过 48px 且明显大于纵向才算。
let touchX = 0
let touchY = 0
function onPointerDown(e: PointerEvent) {
  if (e.pointerType === 'mouse') return
  touchX = e.clientX
  touchY = e.clientY
}
function onPointerUp(e: PointerEvent) {
  if (e.pointerType === 'mouse') return
  const dx = e.clientX - touchX
  const dy = e.clientY - touchY
  if (Math.abs(dx) < 48 || Math.abs(dx) < Math.abs(dy) * 1.5) return
  void (dx < 0 ? next() : prev())
}

onMounted(async () => {
  const el = stage.value
  if (!el) return
  try {
    const clean = await prepareOoxml(props.bytes, { checkZipLimits: false })
    if (gone) return
    deck = await openDeck(clean, el, {
      onChange: (i) => { index.value = i },
      onRendered: () => sanitizeRendered(el),
    })
    if (gone) { deck.dispose(); deck = null; return }
    count.value = deck.count
    index.value = deck.current()
    sanitizeRendered(el)
    unhook = interceptLinks(el)
    window.addEventListener('keydown', onKeydown)
    emit('ready')
  } catch (e) {
    if (!gone) emit('failed', e)
  }
})
onBeforeUnmount(() => {
  gone = true
  window.removeEventListener('keydown', onKeydown)
  unhook?.()
  deck?.dispose()
  deck = null
})
</script>

<template>
  <div class="kfp-pptx" data-testid="pptx-view">
    <!-- 外层留白、内层交给渲染库：库按容器宽度适配页面，内边距放在外层才不会让页面贴边或溢出。 -->
    <div class="kfp-pptx-frame" @pointerdown="onPointerDown" @pointerup="onPointerUp">
      <div ref="stage" class="kfp-pptx-stage" data-testid="pptx-stage"></div>
    </div>
    <div v-if="count > 0" class="kfp-pptx-bar" role="group" :aria-label="t('preview.slides.nav')">
      <button type="button" class="kfp-pptx-btn" :disabled="index <= 0 || busy" data-testid="pptx-prev" @click="prev">{{ t('preview.slides.prev') }}</button>
      <output class="kfp-pptx-pos" aria-live="polite" data-testid="pptx-position">{{ position }}</output>
      <button type="button" class="kfp-pptx-btn" :disabled="index >= count - 1 || busy" data-testid="pptx-next" @click="next">{{ t('preview.slides.next') }}</button>
    </div>
  </div>
</template>

<style scoped>
.kfp-pptx {
  display: flex;
  flex-direction: column;
  height: 100%;
  min-height: 0;
}
/* 纸外跟主题；页面本身按文档自己的配色（多为白底），不反转。 */
.kfp-pptx-frame {
  flex: 1;
  min-height: 0;
  overflow: auto;
  padding: 12px;
  border-radius: 8px;
  background: var(--paper-3, var(--paper-2));
  touch-action: pan-y;
}
.kfp-pptx-stage {
  width: 100%;
}
.kfp-pptx-stage :deep(img) {
  max-width: none;
}
.kfp-pptx-bar {
  flex: none;
  display: flex;
  align-items: center;
  justify-content: center;
  gap: 10px;
  margin-top: 10px;
}
.kfp-pptx-btn {
  min-height: 32px;
  border: 1px solid var(--line);
  background: none;
  color: var(--ink-2);
  font-size: 12px;
  padding: 4px 14px;
  border-radius: 6px;
  cursor: pointer;
}
.kfp-pptx-btn:hover:not(:disabled) {
  border-color: var(--azure);
  color: var(--azure);
}
.kfp-pptx-btn:disabled {
  opacity: 0.4;
  cursor: default;
}
.kfp-pptx-pos {
  min-width: 88px;
  text-align: center;
  font-size: 12px;
  color: var(--ink-2);
  font-variant-numeric: tabular-nums;
}
</style>
