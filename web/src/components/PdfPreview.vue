<script setup lang="ts">
// pdf 富预览渲染：前端 pdf.js，按需分包——本组件只由 FilePreview.vue 在判定
// kind=pdf 时经 defineAsyncComponent 懒加载，pdfjs-dist（及其 worker）因此落进独立 chunk，不撑大主包。
// worker 走**打包产物**（`?url` 静态 import，交给 Vite/Rollup 一并处理进产物），绝不引用 CDN
// （CSP 会挡外联、也保离线可用； 关键约束）。
import { nextTick, ref, onMounted, onBeforeUnmount, watch } from 'vue'
import { getDocument, GlobalWorkerOptions, RenderingCancelledException } from 'pdfjs-dist'
import type { PDFDocumentLoadingTask, PDFDocumentProxy, RenderTask } from 'pdfjs-dist'
import pdfWorkerUrl from 'pdfjs-dist/build/pdf.worker.mjs?url'
import { t } from '../i18n'

const props = defineProps<{ data: Uint8Array }>()

GlobalWorkerOptions.workerSrc = pdfWorkerUrl

const loading = ref(true)
const error = ref('')
const pageNum = ref(1)
const pageCount = ref(0)
const canvasEl = ref<HTMLCanvasElement | null>(null)

// pdf.js 运行时句柄（加载任务 / 文档 / 渲染任务）：非响应式（含内部回调/大对象），Vue 不需要追踪。
// 释放走 loadingTask.destroy()（终止 worker/transport）——PDFDocumentProxy 本身无 destroy，只有
// cleanup（仅清缓存字体，不终止 worker），必须经 loadingTask 才能彻底释放。
let loadingTask: PDFDocumentLoadingTask | null = null
let pdfDoc: PDFDocumentProxy | null = null
let renderTask: RenderTask | null = null

// 换文件、翻页、关闭都会让在途的加载 / 绘制作废：每次 await 之后核对，过期的不再动画布和提示。
let seq = 0

async function loadPdf() {
  destroyDoc()
  const mine = seq
  loading.value = true
  error.value = ''
  try {
    // getDocument 接受原始字节 Uint8Array（内联小文件 / 旁路取回大文件统一走这一口径，见 FilePreview.vue）。
    loadingTask = getDocument({ data: props.data })
    const doc = await loadingTask.promise
    if (mine !== seq) return
    pdfDoc = doc
    pageCount.value = doc.numPages
    pageNum.value = 1
  } catch (e) {
    if (mine === seq) error.value = e instanceof Error ? e.message : String(e)
  } finally {
    if (mine === seq) loading.value = false
  }
  // 画布要等「加载中」收起后才挂上，挂上了再画第一页。
  await nextTick()
  if (mine === seq) await renderPage(1)
}

async function renderPage(n: number) {
  if (!pdfDoc || !canvasEl.value) return
  const mine = ++seq
  cancelRender()
  try {
    const page = await pdfDoc.getPage(n)
    const canvas = canvasEl.value
    if (mine !== seq || !canvas) return
    const viewport = page.getViewport({ scale: 1.3 })
    canvas.width = viewport.width
    canvas.height = viewport.height
    renderTask = page.render({ canvas, viewport })
    await renderTask.promise
  } catch (e) {
    // 翻页过快取消上一页渲染是正常流程，非取消类错误才当真报错。
    if (mine === seq && !(e instanceof RenderingCancelledException)) {
      error.value = e instanceof Error ? e.message : String(e)
    }
  }
}

function cancelRender() {
  try {
    renderTask?.cancel()
  } catch {
    /* 取消已完成/已取消的渲染任务会抛，忽略 */
  }
  renderTask = null
}

function prevPage() {
  if (pageNum.value > 1) {
    pageNum.value--
    void renderPage(pageNum.value)
  }
}
function nextPage() {
  if (pageNum.value < pageCount.value) {
    pageNum.value++
    void renderPage(pageNum.value)
  }
}

function destroyDoc() {
  seq++
  cancelRender()
  pdfDoc = null
  if (loadingTask) {
    void loadingTask.destroy()
    loadingTask = null
  }
}

onMounted(loadPdf)
watch(() => props.data, loadPdf)
onBeforeUnmount(destroyDoc)
</script>

<template>
  <div class="pdf-preview">
    <div v-if="loading" class="pdf-empty">{{ t('preview.loading') }}</div>
    <div v-else-if="error" class="pdf-empty pdf-err">{{ error }}</div>
    <template v-else>
      <div class="pdf-toolbar">
        <button class="pdf-btn" :disabled="pageNum <= 1" @click="prevPage">‹</button>
        <span class="pdf-page">{{ pageNum }} / {{ pageCount }}</span>
        <button class="pdf-btn" :disabled="pageNum >= pageCount" @click="nextPage">›</button>
      </div>
      <div class="pdf-canvas-wrap">
        <canvas ref="canvasEl"></canvas>
      </div>
    </template>
  </div>
</template>

<style scoped>
.pdf-preview {
  display: flex;
  flex-direction: column;
  height: 100%;
  min-height: 0;
}
.pdf-toolbar {
  display: flex;
  align-items: center;
  justify-content: center;
  gap: 10px;
  padding: 6px 0 10px;
  flex: none;
}
.pdf-btn {
  border: 1px solid var(--line);
  background: none;
  color: var(--ink-2);
  font-size: 13px;
  line-height: 1;
  padding: 4px 10px;
  border-radius: 5px;
  cursor: pointer;
}
.pdf-btn:hover:not(:disabled) {
  border-color: var(--azure);
  color: var(--azure);
}
.pdf-btn:disabled {
  opacity: 0.4;
  cursor: default;
}
.pdf-page {
  font-size: 11.5px;
  color: var(--ink-faint);
  min-width: 4em;
  text-align: center;
}
.pdf-canvas-wrap {
  flex: 1;
  min-height: 0;
  overflow: auto;
  display: flex;
}
/* 用自动外边距居中：页面比可视区高时外边距归零，从顶部开始，能滚到顶和底。 */
.pdf-canvas-wrap canvas {
  flex: none;
  margin: auto;
  max-width: 100%;
  height: auto;
  box-shadow: 0 1px 4px rgba(0, 0, 0, 0.15);
}
.pdf-empty {
  margin: auto;
  padding: 24px 12px;
  font-size: 12px;
  color: var(--ink-faint);
  text-align: center;
}
.pdf-err {
  color: var(--vermilion);
}
</style>
