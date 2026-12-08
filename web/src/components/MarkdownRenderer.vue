<script setup lang="ts">
// agent 文本 markdown 渲染（#6 / P12 WS-3；需求 15 折叠块支持）。
// 安全：markdown-it html:true 让受信 md（如归档 <details> 折叠块）原生渲染，但渲染结果**一律过 DOMPurify
//   严格白名单清洗**——<script>/on* 事件/javascript: 协议/未列标签全部剥除（XSS 防线下沉到 sanitizer，
//   既能渲染折叠块又不放过不可信 agent 文本里的注入）。白名单单一配置收口于 util/sanitizeHtml。
// 代码块经 highlight.js 高亮（util/markdownEngines）；渲染结果进 .markdown-body 容器隔离样式。
import { computed, getCurrentInstance, h, inject, onBeforeUnmount, onMounted, ref, render, watch, type AppContext } from 'vue'
import { routerKey } from 'vue-router'
import { markdownEngine } from '../util/markdownEngines'
import { FILE_ANCHOR, PATH_ANCHOR, sanitizeHtml } from '../util/sanitizeHtml'
import { parseActionFileLink } from '../api/actionDossier'
import { actionFileLinkKey, actionFileRoute } from './agentloop/actionDocOpener'
import { chatPathsKey, markPaths, watchPaths } from './chat/chatPaths'
import EmbedHost from './chat/EmbedHost.vue'
import { markEmbeds } from './chat/embedMarks'
import type { ConvEmbed } from '../wire/events'
import { isEcosystemUrl, parseWebUrl, shortLinkLabel } from '../lib/externalLinks'
import { useLinkGateStore } from '../stores/linkGate'
import { copyText } from '../util/clipboard'
import { isLocalImageSrc, localImageName } from '../util/localImage'
import { isDiagramCode, useMarkdownDiagrams } from '../composables/useMarkdownDiagrams'
import { locale, t } from '../i18n'

// variant：chat（默认）= 智能体输出，紧凑、单换行即换行；doc = 成篇的文档（知识页读文档应用文档），
// 按阅读产品排版：标题分级、宽行距、列表 / 表格 / 代码 / 引用各有版式，换行按标准 Markdown（空行分段）。
// noHtml：正文里的原始 HTML 当文字显示、不渲染（云鸢替用户送入的话来源不一定可信，只要 Markdown 的版式）。
// embeds：正文里被识别出来的指令（DK6）；正文里对应位置是 \uE200N\uE201 占位，这里换成文件卡等。
// resolveLocalImage：指向本机文件的图片（相对路径、/ 或 ~ 开头、file://、盘符）怎么取——返回 blob: 地址，读不了返回 null；
// 不给就一律显示占位小卡。无论给不给，这类 src 都不会交给浏览器去请求网页自己的域名。
const props = withDefaults(
  defineProps<{ text: string; variant?: 'chat' | 'doc'; noHtml?: boolean; embeds?: ConvEmbed[]; resolveLocalImage?: (src: string) => Promise<string | null> }>(),
  { variant: 'chat', noHtml: false, embeds: undefined, resolveLocalImage: undefined },
)

// markdown-it 实例整页共用（util/markdownEngines）：chat = 智能体输出，单换行即换行；doc = 成篇文档，按标准 Markdown；
// plain = 原始 HTML 当文字。代码块高亮也在那里。

// 清洗之后再补两处只为排版的外壳（只插入固定的标签与 class，不引入任何外来内容）：
// - 表格包一层可横向滚动的框，宽表不把正文撑出去；
// - 任务列表「- [ ] / - [x]」画成勾选框，而不是方括号原样露出来。
function docShell(html: string): string {
  return html
    .replace(/<table>/g, '<div class="md-table"><table>')
    .replace(/<\/table>/g, '</table></div>')
    .replace(/<li>(\s*<p>)?\[([ xX])\]\s/g, (_m, p: string | undefined, mark: string) =>
      `<li class="md-task">${p ?? ''}<span class="md-check${mark === ' ' ? '' : ' on'}" aria-hidden="true"></span>`)
}

// 行动档案文件的引用（清洗时已改写成 #kite-file: 锚点）：拦下点击，交给行动页打开那一版；
// 不在行动页里（或指向别的行动）就带用户去那条行动。认不出的锚点什么也不做。
const openFile = inject(actionFileLinkKey, null)
const router = inject(routerKey, null)
function onClick(e: MouseEvent) {
  if (diagrams.onClick(e)) {
    e.preventDefault()
    return
  }
  const copy = (e.target as HTMLElement | null)?.closest?.('.md-copy')
  if (copy instanceof HTMLElement) {
    e.preventDefault()
    void copyCode(copy)
    return
  }
  const a = (e.target as HTMLElement | null)?.closest?.('a')
  const href = a?.getAttribute('href') ?? ''
  // 网页链接（CHAT-D 设计 I44）：一律交给 linkGate——生态站点直接新标签页，别的先过云鸢自己的确认框。
  if (a && parseWebUrl(href)) {
    e.preventDefault()
    useLinkGateStore().open(href, a)
    return
  }
  // 本机路径的锚点：对话页里已经换成路径记号，走到这里只会是不在对话页的渲染；一律不让浏览器跳走。
  if (href.startsWith(PATH_ANCHOR)) return void e.preventDefault()
  if (!href.startsWith(FILE_ANCHOR)) return
  e.preventDefault()
  let raw = ''
  try {
    raw = decodeURIComponent(href.slice(FILE_ANCHOR.length))
  } catch {
    return
  }
  const ref = parseActionFileLink(raw)
  if (!ref) return
  if (openFile) openFile(ref)
  else if (router) void router.push(actionFileRoute(ref))
}

// 代码块右上角的「复制」：复制 code 的原文（不含高亮标签与按钮文字），1.5 秒内显示结果再复原；同一时刻只有被点的那一个变。
let copyShown: { label: HTMLElement; timer: ReturnType<typeof setTimeout> } | null = null
function resetCopy() {
  if (!copyShown) return
  clearTimeout(copyShown.timer)
  copyShown.label.textContent = t('md.copy')
  copyShown = null
}
async function copyCode(btn: HTMLElement) {
  const pre = btn.closest('.md-code')?.querySelector('pre')
  const code = pre?.querySelector('code') ?? pre
  const label = btn.querySelector<HTMLElement>('.md-copy-t')
  if (!code || !label) return
  const ok = await copyText(code.textContent ?? '')
  resetCopy()
  label.textContent = ok ? t('md.copied') : t('md.copy.failed')
  copyShown = { label, timer: setTimeout(resetCopy, 1500) }
}
onBeforeUnmount(resetCopy)

// 中键点链接浏览器会直接新开标签页、绕过上面的确认：同样拦下来交给 linkGate。
function onAuxClick(e: MouseEvent) {
  if (e.button === 1) onClick(e)
}

// 对话页：裸网址显示成域名（完整地址在悬停提示里）、外部站点带一个小箭头；
// 挂在对话页里（有 chatPathsKey）时再给文件路径打记号，滚进视野后由 watchPaths 判断、升级成文件小卡。
// 这两步都在清洗之后，只插入固定的标签、class 与 data 属性，文字一律走 textContent。
const paths = inject(chatPathsKey, null)
// 每个代码块（pre）包一层 div.md-code，右上角放一个固定的「复制」按钮（标签、class 固定，文字走 textContent）。
function wrapCode(box: ParentNode, diagram: boolean) {
  for (const pre of Array.from(box.querySelectorAll('pre'))) {
    const shell = document.createElement('div')
    shell.setAttribute('class', 'md-code')
    const btn = document.createElement('button')
    btn.setAttribute('type', 'button')
    btn.setAttribute('class', 'md-copy')
    btn.setAttribute('aria-label', t('md.copy.aria'))
    const ico = document.createElement('i')
    ico.setAttribute('class', 'wb-ico')
    ico.setAttribute('aria-hidden', 'true')
    const label = document.createElement('span')
    label.setAttribute('class', 'md-copy-t')
    label.setAttribute('aria-live', 'polite')
    label.textContent = t('md.copy')
    btn.append(ico, label)
    pre.replaceWith(shell)
    if (diagram && isDiagramCode(pre.querySelector('code'), pre.textContent ?? '')) {
      // 流程图：头部左侧〔图｜源码〕、右侧〔复制〕；图区与源码二选一显示，画出来之前只有源码（切换隐藏）。
      shell.setAttribute('class', 'md-code md-diagram')
      shell.setAttribute('data-view', 'source')
      const bar = document.createElement('div')
      bar.setAttribute('class', 'md-dg-bar')
      const tabs = document.createElement('div')
      tabs.setAttribute('class', 'md-dg-tabs')
      tabs.setAttribute('role', 'group')
      tabs.hidden = true
      for (const [view, key] of [['diagram', 'md.diagram.view'], ['source', 'md.diagram.source']] as const) {
        const tab = document.createElement('button')
        tab.setAttribute('type', 'button')
        tab.setAttribute('class', 'md-dg-tab')
        tab.setAttribute('data-view', view)
        tab.setAttribute('aria-pressed', String(view === 'source'))
        tab.textContent = t(key)
        tabs.append(tab)
      }
      bar.append(tabs, btn)
      const note = document.createElement('div')
      note.setAttribute('class', 'md-dg-note')
      note.hidden = true
      const view = document.createElement('div')
      view.setAttribute('class', 'md-dg-view')
      shell.append(bar, note, view, pre)
    } else shell.append(pre, btn)
  }
}
// 清洗之后一次解析、一次序列化：清洗后的字符串放进一个 template（内容是惰性的、不会触发图片请求），
// 依次做「本机图片 src 挪到 data-local-src」「代码块外壳」「链接装饰」「嵌入记号」「路径记号」，最后序列化一次。
// 只插入固定的标签、class 与 data 属性，文字一律走 textContent。
function enhance(clean: string, doc: boolean): string {
  const shelled = doc ? docShell(clean) : clean
  if (typeof document === 'undefined') return shelled
  // 成篇文档只有含代码块或图片时才需要再走一遍 DOM；没有就原样返回。
  if (doc && !shelled.includes('<pre') && !shelled.includes('<img')) return shelled
  const tpl = document.createElement('template')
  tpl.innerHTML = shelled
  const box = tpl.content
  let changed = !doc
  for (const img of Array.from(box.querySelectorAll('img[src]'))) {
    const src = img.getAttribute('src') ?? ''
    if (!isLocalImageSrc(src)) continue
    img.setAttribute('data-local-src', src)
    img.removeAttribute('src')
    changed = true
  }
  if (doc) {
    if (shelled.includes('<pre')) {
      wrapCode(box, true)
      changed = true
    }
    return changed ? tpl.innerHTML : shelled
  }
  wrapCode(box, !props.noHtml)
  for (const a of Array.from(box.querySelectorAll('a[href]'))) {
    const u = parseWebUrl(a.getAttribute('href') ?? '')
    if (!u) continue
    a.classList.add('md-link')
    if (!isEcosystemUrl(u)) a.classList.add('ext')
    const text = (a.textContent ?? '').trim()
    if (text === u.href || text === u.href.replace(/\/$/, '') || `https://${text}` === u.href || `http://${text}` === u.href) a.textContent = shortLinkLabel(u)
    a.setAttribute('title', u.href)
  }
  markEmbeds(box, (props.embeds ?? []).map((e) => e.layout))
  if (paths) markPaths(box)
  // 不在对话页（没有路径判断）：本机路径的锚点拆成纯文字，不留假链接。
  else for (const a of Array.from(box.querySelectorAll(`a[href^="${PATH_ANCHOR}"]`))) a.replaceWith(...Array.from(a.childNodes))
  return tpl.innerHTML
}

// 渲染结果按输入复用（模块级 LRU，最多 100 条、总字符不超过 4,000,000）：同一段正文换个行或回到视口再挂上时不重算。
// 键 = 写法、是否纯文本、有无路径判断、界面语言、嵌入布局、原文——这些就是输出的全部输入。
const RENDER_MAX_ENTRIES = 100
const RENDER_MAX_CHARS = 4_000_000
const rendered = new Map<string, string>()
let renderedChars = 0
function renderOnce(key: string, make: () => string): string {
  const hit = rendered.get(key)
  if (hit !== undefined) {
    rendered.delete(key)
    rendered.set(key, hit)
    return hit
  }
  const out = make()
  rendered.set(key, out)
  renderedChars += key.length + out.length
  for (const [oldest, v] of rendered) {
    if (rendered.size <= RENDER_MAX_ENTRIES && renderedChars <= RENDER_MAX_CHARS) break
    rendered.delete(oldest)
    renderedChars -= oldest.length + v.length
  }
  return out
}

const html = computed(() => {
  const text = props.text ?? ''
  const doc = props.variant === 'doc'
  const layouts = doc ? [] : (props.embeds ?? []).map((e) => e.layout)
  const key = `${doc ? 'doc' : props.noHtml ? 'plain' : 'chat'}|${paths ? 1 : 0}|${locale.value}|${layouts.join(',')}|${text}`
  return renderOnce(key, () => enhance(sanitizeHtml(markdownEngine(doc ? 'doc' : props.noHtml ? 'plain' : 'chat').render(text)), doc))
})
const body = ref<HTMLElement | null>(null)
let stopPaths: (() => void) | null = null

// 占位上挂的组件：v-html 每次重算都会换掉宿主元素；DOM 更新后先卸掉旧宿主上的（已脱离文档也照样卸）、再挂新的，卸载时全部卸掉（不留泄漏）。
// 挂上去的组件要能拿到对话页注入的东西（文件状态、输入框、i18n）：用当前实例的 provides 作它的应用上下文。
const instance = getCurrentInstance()
const hostContext: AppContext | null = instance
  ? ({ ...instance.appContext, provides: (instance as unknown as { provides: Record<string | symbol, unknown> }).provides } as AppContext)
  : null
const diagrams = useMarkdownDiagrams(body, () => hostContext)
let embedHosts: HTMLElement[] = []
function unmountEmbeds() {
  for (const el of embedHosts) render(null, el)
  embedHosts = []
}
function mountEmbeds() {
  const list = props.embeds
  if (!body.value || !list?.length) return
  for (const el of Array.from(body.value.querySelectorAll<HTMLElement>('.md-embed[data-embed]'))) {
    const embed = list[Number(el.dataset.embed)]
    if (!embed) continue
    const vnode = h(EmbedHost, { embed, layout: el.dataset.layout === 'block' ? 'block' : 'inline' })
    if (hostContext) vnode.appContext = hostContext
    render(vnode, el)
    embedHosts.push(el)
  }
}
// 本机图片：没有 resolver 一律占位小卡；有就进入视野才读（同时最多 4 张），读到换成图、读不到出「没能打开」。
const LOCAL_IMG_PARALLEL = 4
let imgGen = 0
let imgObserver: IntersectionObserver | null = null
let imgActive = 0
const imgWaiting: Array<() => void> = []
function imgCard(img: HTMLElement, key: 'loading' | 'elsewhere' | 'failed', name: string): HTMLElement {
  img.hidden = true
  let card = img.nextElementSibling instanceof HTMLElement && img.nextElementSibling.classList.contains('md-localimg') ? img.nextElementSibling : null
  if (!card) {
    card = document.createElement('span')
    card.setAttribute('class', 'md-localimg')
    card.setAttribute('role', 'img')
    const ico = document.createElement('i')
    ico.setAttribute('class', 'wb-ico')
    ico.setAttribute('aria-hidden', 'true')
    card.append(ico, document.createElement('span'))
    img.after(card)
  }
  card.setAttribute('aria-label', name)
  card.lastElementChild!.textContent = t(`md.localImage.${key}`, { name })
  return card
}
function pumpImages() {
  while (imgActive < LOCAL_IMG_PARALLEL && imgWaiting.length) {
    imgActive++
    imgWaiting.shift()!()
  }
}
function loadLocalImage(img: HTMLImageElement, gen: number) {
  const src = img.getAttribute('data-local-src') ?? ''
  const name = localImageName(src, img.getAttribute('alt') ?? '')
  const resolve = props.resolveLocalImage
  if (!resolve) {
    imgCard(img, 'elsewhere', name)
    return
  }
  imgCard(img, 'loading', name)
  imgWaiting.push(() => {
    void resolve(src)
      .catch(() => null)
      .then((url) => {
        if (gen !== imgGen) return
        if (url) {
          img.src = url
          img.hidden = false
          if (img.nextElementSibling?.classList.contains('md-localimg')) img.nextElementSibling.remove()
        } else imgCard(img, 'failed', name)
      })
      .finally(() => {
        imgActive--
        pumpImages()
      })
  })
  pumpImages()
}
function settleLocalImages() {
  imgObserver?.disconnect()
  imgObserver = null
  imgGen++
  const gen = imgGen
  imgWaiting.length = 0
  if (!body.value) return
  const imgs = Array.from(body.value.querySelectorAll<HTMLImageElement>('img[data-local-src]'))
  if (!imgs.length) return
  if (!props.resolveLocalImage || typeof IntersectionObserver === 'undefined') {
    for (const img of imgs) loadLocalImage(img, gen)
    return
  }
  // 观察的是占位卡（图本身是隐藏的）：卡进入视野再读，读完换成图。
  const byCard = new Map<Element, HTMLImageElement>()
  imgObserver = new IntersectionObserver((entries) => {
    for (const e of entries) {
      const img = byCard.get(e.target)
      if (!e.isIntersecting || !img) continue
      imgObserver?.unobserve(e.target)
      loadLocalImage(img, gen)
    }
  })
  for (const img of imgs) {
    const card = imgCard(img, 'loading', localImageName(img.getAttribute('data-local-src') ?? '', img.getAttribute('alt') ?? ''))
    byCard.set(card, img)
    imgObserver.observe(card)
  }
}
watch(
  [html, () => props.embeds],
  () => {
    unmountEmbeds()
    mountEmbeds()
  },
  { flush: 'post' },
)
watch(html, settleLocalImages, { flush: 'post' })
watch(html, diagrams.settle, { flush: 'post' })
onMounted(() => {
  settleLocalImages()
  mountEmbeds()
  if (paths && body.value) stopPaths = watchPaths(body.value, paths)
})
onBeforeUnmount(() => {
  imgGen++
  imgObserver?.disconnect()
  imgWaiting.length = 0
  stopPaths?.()
  unmountEmbeds()
})
</script>

<template>
  <!-- v-html 安全前提：渲染结果已过 DOMPurify 白名单清洗，无 <script>/事件属性/越白名单标签。 -->
  <div ref="body" class="markdown-body" :class="{ 'md-doc': variant === 'doc' }" @click="onClick" @auxclick="onAuxClick" v-html="html"></div>
</template>

<style scoped>
/* .markdown-body 容器隔离 markdown 生成的标签样式，避免污染全局 / 被全局破坏。 */
.markdown-body {
  font-size: 13.5px;
  line-height: 1.6;
  color: var(--ink);
  word-break: break-word;
  overflow-wrap: anywhere;
}
.markdown-body :deep(p) {
  margin: 0 0 8px;
}
.markdown-body :deep(p:last-child) {
  margin-bottom: 0;
}
.markdown-body :deep(h1),
.markdown-body :deep(h2),
.markdown-body :deep(h3),
.markdown-body :deep(h4) {
  font-size: 14.5px;
  font-weight: 600;
  margin: 12px 0 6px;
  line-height: 1.4;
}
.markdown-body :deep(ul),
.markdown-body :deep(ol) {
  margin: 4px 0 8px;
  padding-left: 22px;
}
.markdown-body :deep(li) {
  margin: 2px 0;
}
.markdown-body :deep(code) {
  font-family: var(--mono);
  font-size: 12.5px;
  background: var(--paper);
  border: 1px solid var(--line);
  border-radius: 4px;
  padding: 1px 5px;
  word-break: break-all;
}
.markdown-body :deep(pre) {
  background: var(--paper);
  border: 1px solid var(--line);
  border-radius: 8px;
  padding: 10px 12px;
  overflow-x: auto;
  margin: 8px 0;
}
.markdown-body :deep(.md-code) { position: relative; }
/* 复制按钮在代码块右上角的内边距里，不随代码横向滚动；桌面上悬停或获得焦点时出现，触屏一直显示。 */
.markdown-body :deep(.md-copy) {
  position: absolute; top: 5px; right: 5px; z-index: 1;
  display: inline-flex; align-items: center; gap: 4px; min-width: 28px; min-height: 28px; padding: 0 8px;
  border: 1px solid var(--line); border-radius: 6px; background: var(--paper-2); color: var(--ink-2);
  font: inherit; font-size: 12px; line-height: 1; cursor: pointer;
  opacity: 0; transition: opacity .15s;
}
.markdown-body :deep(.md-localimg) { display: inline-flex; align-items: center; gap: 6px; max-width: 100%; padding: 6px 10px; border: 1px solid var(--line); border-radius: 8px; background: var(--paper); color: var(--ink-3, var(--ink)); font-size: 12.5px; line-height: 1.4; vertical-align: middle; }
.markdown-body :deep(.md-localimg .wb-ico) { --src: url(/icons/wb/image.svg); width: 14px; height: 14px; }
.markdown-body :deep(.md-copy .wb-ico) { --src: url(/icons/chat/copy.svg); width: 13px; height: 13px; }
.markdown-body :deep(.md-copy:hover) { color: var(--ink); border-color: var(--line-2); }
.markdown-body :deep(.md-code:hover .md-copy), .markdown-body :deep(.md-code:focus-within .md-copy) { opacity: 1; }
@media (hover: none) { .markdown-body :deep(.md-copy) { opacity: 1; } }
@media (prefers-reduced-motion: reduce) { .markdown-body :deep(.md-copy) { transition: none; } }
/* 流程图块：头部一行（左〔图｜源码〕、右〔复制〕，复制按钮在这里不再浮着），图区宽于容器时横向滚动，源码与图二选一。 */
.markdown-body :deep(.md-dg-bar) { display: flex; align-items: center; justify-content: space-between; gap: 8px; margin-bottom: 6px; }
.markdown-body :deep(.md-diagram .md-copy) { position: static; opacity: 1; }
.markdown-body :deep(.md-dg-tabs) { display: inline-flex; border: 1px solid var(--line); border-radius: 6px; overflow: hidden; }
.markdown-body :deep(.md-dg-tab) { min-height: 28px; padding: 0 12px; border: 0; background: var(--paper-2); color: var(--ink-2); font: inherit; font-size: 12px; cursor: pointer; }
.markdown-body :deep(.md-dg-tab + .md-dg-tab) { border-left: 1px solid var(--line); }
.markdown-body :deep(.md-dg-tab[aria-pressed='true']) { background: var(--paper); color: var(--ink); font-weight: 600; }
.markdown-body :deep(.md-dg-note) { margin-bottom: 6px; font-size: 12.5px; color: var(--ink-2); }
.markdown-body :deep(.md-dg-view) { overflow-x: auto; padding: 8px 4px; background: var(--paper); border: 1px solid var(--line); border-radius: 8px; }
.markdown-body :deep(.md-dg-view svg) { display: block; margin: 0 auto; height: auto; cursor: zoom-in; }
.markdown-body :deep(.md-diagram[data-view='source'] .md-dg-view), .markdown-body :deep(.md-diagram[data-view='diagram'] pre) { display: none; }
.markdown-body :deep(.md-diagram[data-view='source'] pre) { margin-top: 0; }
.markdown-body :deep(pre code) {
  background: none;
  border: none;
  padding: 0;
  font-size: 12.5px;
  word-break: normal;
}
/* 折叠块（归档思考 / 工具结果，需求 15）：默认收起，summary 可点、有手型与轻量边框。 */
.markdown-body :deep(details) {
  margin: 8px 0;
  border: 1px solid var(--line);
  border-radius: 8px;
  padding: 6px 12px;
  background: var(--paper);
}
.markdown-body :deep(summary) {
  cursor: pointer;
  color: var(--ink-2);
  font-size: 12.5px;
  user-select: none;
}
.markdown-body :deep(details[open]) {
  padding-bottom: 10px;
}
.markdown-body :deep(blockquote) {
  margin: 8px 0;
  padding: 2px 12px;
  border-left: 3px solid var(--line);
  color: var(--ink-2);
}
.markdown-body :deep(a) {
  color: var(--azure);
  text-decoration: underline;
}
/* 网页链接：下划线压淡，外部站点后面跟一个小箭头（点了先确认）。 */
.markdown-body :deep(a.md-link) {
  color: var(--azure-ink);
  text-decoration-color: var(--azure-soft);
  text-underline-offset: 3px;
}
.markdown-body :deep(a.md-link.ext)::after {
  content: '';
  display: inline-block;
  width: 0.78em;
  height: 0.78em;
  margin-left: 2px;
  vertical-align: -0.05em;
  background: currentColor;
  -webkit-mask: url(/icons/chat/arrow-up-right.svg) center/contain no-repeat;
  mask: url(/icons/chat/arrow-up-right.svg) center/contain no-repeat;
}
/* 文件小卡的样式在 workbench.css（.md-path.ok）：正文与动作行共用一份。 */
/* 文件卡宿主（.md-embed-row / .md-embed）的样式也在 workbench.css。 */
.markdown-body :deep(table) {
  border-collapse: collapse;
  margin: 8px 0;
  font-size: 12.5px;
}
.markdown-body :deep(th),
.markdown-body :deep(td) {
  border: 1px solid var(--line);
  padding: 4px 8px;
}
/* highlight.js token 配色（轻量内联，避免引整套 theme css）。 */
.markdown-body :deep(.hljs-keyword),
.markdown-body :deep(.hljs-built_in) {
  color: var(--azure);
}
.markdown-body :deep(.hljs-string),
.markdown-body :deep(.hljs-attr) {
  color: var(--teal);
}
.markdown-body :deep(.hljs-comment) {
  color: var(--ink-faint);
  font-style: italic;
}
.markdown-body :deep(.hljs-number),
.markdown-body :deep(.hljs-literal) {
  color: var(--vermilion);
}

/* ── 成篇文档（variant="doc"）：向阅读产品看齐的版式 ── */
.markdown-body.md-doc {
  font-size: 15px;
  line-height: 1.85;
  color: var(--ink);
  word-break: normal;
  overflow-wrap: break-word;
}
.md-doc :deep(> :first-child) { margin-top: 0; }
.md-doc :deep(p),
.md-doc :deep(li) { text-wrap: pretty; }
.md-doc :deep(p) { margin: 0 0 1em; }
.md-doc :deep(h1),
.md-doc :deep(h2),
.md-doc :deep(h3),
.md-doc :deep(h4),
.md-doc :deep(h5),
.md-doc :deep(h6) {
  color: var(--ink);
  font-weight: 650;
  letter-spacing: .01em;
  text-wrap: balance;
  scroll-margin-top: 16px;
}
.md-doc :deep(h1) { font-size: 26px; line-height: 1.35; margin: 0 0 .9em; font-weight: 700; }
.md-doc :deep(h2) { font-size: 20px; line-height: 1.4; margin: 2em 0 .75em; padding-bottom: .4em; border-bottom: 1px solid var(--line-2); }
.md-doc :deep(h3) { font-size: 17px; line-height: 1.45; margin: 1.7em 0 .6em; }
.md-doc :deep(h4) { font-size: 15.5px; line-height: 1.5; margin: 1.5em 0 .5em; }
.md-doc :deep(h5),
.md-doc :deep(h6) { font-size: 15px; line-height: 1.5; margin: 1.4em 0 .4em; color: var(--ink-2); }
.md-doc :deep(strong) { font-weight: 650; color: var(--ink); }
.md-doc :deep(ul),
.md-doc :deep(ol) { margin: 0 0 1em; padding-left: 1.6em; }
.md-doc :deep(li) { margin: .4em 0; padding-left: .2em; }
.md-doc :deep(li > ul),
.md-doc :deep(li > ol) { margin: .3em 0 .2em; }
.md-doc :deep(li > p) { margin: 0 0 .4em; }
.md-doc :deep(li::marker) { color: var(--ink-faint); }
.md-doc :deep(ol > li::marker) { font-variant-numeric: tabular-nums; font-weight: 600; }
.md-doc :deep(li.md-task) { list-style: none; position: relative; }
.md-doc :deep(.md-check) {
  position: absolute; left: -1.35em; top: .42em;
  width: 15px; height: 15px; box-sizing: border-box;
  border: 1.5px solid var(--ink-faint); border-radius: 4px;
}
.md-doc :deep(.md-check.on) { background: var(--azure); border-color: var(--azure); }
.md-doc :deep(.md-check.on)::after {
  content: ''; position: absolute; inset: 1px; background: #fff;
  -webkit-mask: url(/icons/wb/check.svg) center / contain no-repeat;
  mask: url(/icons/wb/check.svg) center / contain no-repeat;
}
.md-doc :deep(code) {
  font-size: .86em;
  background: var(--paper-3);
  border: 0;
  border-radius: 5px;
  padding: .15em .42em;
  color: var(--ink);
  word-break: normal;
  overflow-wrap: anywhere;
}
.md-doc :deep(pre) {
  margin: 0 0 1.2em;
  padding: 14px 16px;
  background: var(--paper-3);
  border: 1px solid var(--line-2);
  border-radius: 10px;
  line-height: 1.65;
}
.md-doc :deep(pre code) { font-size: 12.5px; color: var(--ink); overflow-wrap: normal; }
.md-doc :deep(blockquote) {
  margin: 0 0 1.2em;
  padding: .7em 1.1em;
  border-left: 3px solid var(--azure-soft);
  border-radius: 0 8px 8px 0;
  background: var(--azure-wash);
  color: var(--ink);
}
.md-doc :deep(blockquote > :last-child) { margin-bottom: 0; }
.md-doc :deep(hr) { height: 1px; margin: 2.2em 0; border: 0; background: var(--line); }
.md-doc :deep(a) { color: var(--azure-ink); text-decoration: underline; text-decoration-color: var(--azure-soft); text-underline-offset: 3px; }
.md-doc :deep(a:hover) { text-decoration-color: currentColor; }
.md-doc :deep(img) { max-width: 100%; height: auto; border-radius: 8px; }
.md-doc :deep(.md-table) {
  margin: 0 0 1.3em;
  overflow-x: auto;
  border: 1px solid var(--line);
  border-radius: 10px;
}
.md-doc :deep(.md-table table) { width: 100%; margin: 0; border-collapse: collapse; font-size: 13.5px; line-height: 1.6; }
.md-doc :deep(.md-table th),
.md-doc :deep(.md-table td) { border: 0; border-bottom: 1px solid var(--line-2); padding: 9px 14px; text-align: left; vertical-align: top; }
.md-doc :deep(.md-table th) { background: var(--paper-3); color: var(--ink); font-weight: 600; white-space: nowrap; }
.md-doc :deep(.md-table tr:last-child td) { border-bottom: 0; }
.md-doc :deep(.md-table tbody tr) { transition: background-color .15s; }
.md-doc :deep(.md-table tbody tr:hover) { background: color-mix(in srgb, var(--paper-3) 55%, transparent); }
.md-doc :deep(details) { background: var(--paper-3); border-color: var(--line-2); }
@media (prefers-reduced-motion: reduce) {
  .md-doc :deep(.md-table tbody tr) { transition: none; }
}
</style>
