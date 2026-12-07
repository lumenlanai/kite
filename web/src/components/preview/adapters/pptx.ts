// pptx → 单页翻看（@aiden0z/pptx-renderer 1.4.0 薄封装；换库只改这一个文件）。
//
// 一次只画一页、只解当前页（lazySlides / lazyMedia）；包大小上限用库自带的推荐值；
// 不用 PDF 兜底（pdfjs:false）；外部媒体一律不取（externalMedia:'block'，与 ooxmlSanitize 双保险）。
export interface SlideDeck {
  count: number
  current(): number
  go(index: number): Promise<void>
  dispose(): void
}

export async function openDeck(
  bytes: Uint8Array,
  container: HTMLElement,
  hooks: { onChange: (index: number) => void; onRendered: (el: HTMLElement) => void },
): Promise<SlideDeck> {
  const { PptxViewer, RECOMMENDED_ZIP_LIMITS } = await import('@aiden0z/pptx-renderer')
  const viewer = await PptxViewer.open(bytes, container, {
    renderMode: 'slide',
    fitMode: 'contain',
    zipLimits: RECOMMENDED_ZIP_LIMITS,
    lazyMedia: true,
    lazySlides: true,
    pdfjs: false,
    externalMedia: 'block',
    onSlideChange: hooks.onChange,
    onSlideRendered: (_index, el) => hooks.onRendered(el),
  })
  return {
    count: viewer.slideCount,
    current: () => viewer.currentSlideIndex,
    go: (index) => viewer.goToSlide(index),
    dispose: () => viewer.destroy(),
  }
}
