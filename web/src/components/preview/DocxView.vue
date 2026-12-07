<script setup lang="ts">
// docx 纸面版式：先剥外链与过解压上限，再交渲染库；渲染完清理 DOM、接管超链接。
// 浏览器画不了的 wmf / emf 图换成灰色占位框。只在打开 docx 时由 FilePreview 动态加载。
import { onBeforeUnmount, onMounted, ref } from 'vue'
import { interceptLinks, prepareOoxml, sanitizeRendered } from '../../util/ooxmlSanitize'
import { renderDocx, UNSUPPORTED_IMAGE } from './adapters/docx'
import { t } from '../../i18n'

const props = defineProps<{ bytes: Uint8Array }>()
const emit = defineEmits<{ ready: []; failed: [unknown] }>()

const body = ref<HTMLElement | null>(null)
const styles = ref<HTMLElement | null>(null)
const host = ref<HTMLElement | null>(null)
let unhook: (() => void) | null = null
let resize: ResizeObserver | null = null
let gone = false

// 纸面按原尺寸排版（A4 约 794px 宽）；窄屏时整体等比缩小到放得下，不让人横着拖一页纸。
function fit() {
  const wrap = body.value?.querySelector<HTMLElement>('.kfp-docx-wrapper')
  const page = wrap?.querySelector<HTMLElement>('section.kfp-docx')
  const width = host.value?.clientWidth ?? 0
  if (!wrap || !page || !width) return
  wrap.style.zoom = ''
  const need = page.offsetWidth + 24
  wrap.style.zoom = need > width ? String(Math.max(0.3, width / need)) : ''
}

function placeholder(img: HTMLImageElement) {
  const box = document.createElement('span')
  box.className = 'kfp-img-ph'
  box.textContent = t('preview.imageUnavailable')
  const w = img.style.width || (img.width ? `${img.width}px` : '')
  const h = img.style.height || (img.height ? `${img.height}px` : '')
  if (w) box.style.width = w
  if (h) box.style.height = h
  img.replaceWith(box)
}

// 图片解不出来（损坏、格式浏览器不认）时也换占位框，不留破图标。
function onImgError(e: Event) {
  if (e.target instanceof HTMLImageElement && body.value?.contains(e.target)) placeholder(e.target)
}

onMounted(async () => {
  const el = body.value
  const css = styles.value
  if (!el || !css) return
  try {
    const clean = await prepareOoxml(props.bytes, { checkZipLimits: true })
    if (gone) return
    await renderDocx(clean, el, css)
    if (gone) return
    sanitizeRendered(el)
    for (const img of Array.from(el.querySelectorAll('img'))) {
      if (UNSUPPORTED_IMAGE.test(img.getAttribute('src') ?? '')) placeholder(img)
    }
    el.addEventListener('error', onImgError, true)
    unhook = interceptLinks(el)
    fit()
    if (typeof ResizeObserver !== 'undefined' && host.value) {
      resize = new ResizeObserver(fit)
      resize.observe(host.value)
    }
    emit('ready')
  } catch (e) {
    if (!gone) emit('failed', e)
  }
})
onBeforeUnmount(() => {
  gone = true
  unhook?.()
  resize?.disconnect()
  body.value?.removeEventListener('error', onImgError, true)
})
</script>

<template>
  <div ref="host" class="kfp-docx-host" data-testid="docx-view">
    <div ref="styles" hidden></div>
    <div ref="body" class="kfp-docx-body"></div>
  </div>
</template>

<style scoped>
/* 纸外跟主题，纸面一律白纸（文档自己的颜色不反转）。 */
.kfp-docx-host {
  height: 100%;
  background: var(--paper-3, var(--paper-2));
  border-radius: 8px;
  overflow: auto;
}
.kfp-docx-body :deep(.kfp-docx-wrapper) {
  background: transparent;
  padding: 20px 12px;
  display: flex;
  flex-direction: column;
  align-items: center;
}
.kfp-docx-body :deep(section.kfp-docx) {
  background: #fff;
  color: #000;
  box-shadow: 0 1px 4px rgb(0 0 0 / 18%);
  margin-bottom: 16px;
  flex: none;
}
.kfp-docx-body :deep(.kfp-img-ph) {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  min-width: 120px;
  min-height: 60px;
  max-width: 100%;
  box-sizing: border-box;
  background: #eef0f2;
  border: 1px dashed #b8bec6;
  color: #6b7380;
  font-size: 12px;
  text-align: center;
}
@media (max-width: 520px) {
  .kfp-docx-body :deep(.kfp-docx-wrapper) {
    padding: 10px 0;
  }
}
</style>
