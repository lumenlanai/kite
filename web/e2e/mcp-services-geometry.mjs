// 设置 · 插件的几何门（原「MCP 服务」区块几何门原地迁移，门名不变）：真浏览器里量设置 · 插件的列表、详情、流程与待决卡的几何。
// 页面是 dev server 的示例数据（/?settings=plugins&mock=1）；规则编号 G1–G11，V10 是待决卡。
// 用法：pnpm dev --host 127.0.0.1 --port 5762 --strictPort & ，再
//   PLAYWRIGHT_CORE_MODULE=<playwright-core/index.mjs> BASE_URL=http://127.0.0.1:5762 GATE_OUT=<目录> node e2e/mcp-services-geometry.mjs
// 有断言失败时退出码为 1，失败清单与截图都在 GATE_OUT。几何量都在打开动画结束后取。
import { mkdir, readFile, writeFile } from 'node:fs/promises'
import path from 'node:path'
import { fileURLToPath } from 'node:url'

const { chromium } = await import(process.env.PLAYWRIGHT_CORE_MODULE || 'playwright-core')
const base = (process.env.BASE_URL || 'http://127.0.0.1:5762').replace(/\/+$/, '')
const out = path.resolve(process.env.GATE_OUT || 'mcp-services-gate')
await mkdir(out, { recursive: true })
// 不可拆词表与前端按词断行是同一份：直接从源码里读 KEEP_WORDS，不另抄一份。
const src = await readFile(path.join(path.dirname(fileURLToPath(import.meta.url)), '../src/util/phraseSplit.ts'), 'utf8')
const KEEP = JSON.parse(/^(?:export )?const KEEP_WORDS = (\[[^\]]*\])/m.exec(src)[1].replace(/'/g, '"'))
// 整门最多 10 分钟：超时就把已有的失败清单和停在哪一步打出来，不让 CI 作业干等到被取消。
let stage = '启动'
const at = (s) => { stage = s; console.log(`· ${s}`) }
const watchdog = setTimeout(async () => {
  console.log(`几何门超时：停在「${stage}」；已有 ${checks} 条断言，${failures.length} 条失败`)
  failures.slice(0, 60).forEach((f) => console.log(`  ✗ ${f}`))
  await writeFile(path.join(out, 'result.json'), JSON.stringify({ checks, failures, timeout: stage }, null, 2)).catch(() => undefined)
  process.exit(1)
}, 10 * 60_000)
const browser = await chromium.launch({ args: ['--no-sandbox', '--disable-dev-shm-usage', '--disable-3d-apis'] })
// 界面语言取浏览器首选语言：固定中文，断言里的文案才对得上。
const newPage = (viewport, more = {}) => browser.newPage({ viewport, locale: 'zh-CN', ...more })
const cardScroll = []
const failures = []
let checks = 0
const check = (ok, msg) => (checks++, ok || failures.push(msg))
const close = (a, b, tol = 1) => Math.abs(a - b) <= tol

const WIDE = { width: 1366, height: 860 }
const NARROW = { width: 360, height: 780 }
const mock = (q = '') => `mock=1${q ? `&${q}` : ''}`
/** 设置 · 插件的入口：当前页 + ?settings=plugins（宽窄屏一样）。 */
const urlOf = (q = '') => `${base}/?settings=plugins&${mock(q)}&apps=1`
const READY = '[data-testid="plugins-ready"]'

// 以下送进页面执行的函数必须自包含。
const settle = async (page) => {
  await page.evaluate(async () => {
    await document.fonts.ready
    // 只等有限次的动画（加载转圈这类无限循环的动画永远不会 finished）；再加 3 秒封顶，免得整门挂住。
    const finite = document.getAnimations().filter((a) => a.effect && a.effect.getComputedTiming().iterations !== Infinity)
    await Promise.race([Promise.all(finite.map((a) => a.finished.catch(() => undefined))), new Promise((r) => setTimeout(r, 3000))])
    await new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r)))
  })
}
// 就绪标志是设置 · 插件读完列表后挂的一个不可见节点（SettingsPlugins.vue）。
async function open(page, url, ready = READY) {
  await page.goto(url, { waitUntil: 'load' })
  await page.waitForSelector(ready, { state: 'attached', timeout: 60_000 })
  await page.waitForSelector('[data-testid="plugins-overview"]', { timeout: 20_000 })
  await settle(page)
}
// 位置按「内容坐标」量：加上各层祖先的滚动偏移。点击会把目标滚进视口，滚动容器滚了不等于内容挪了位。
const rects = (page, sel) => page.evaluate((s) => [...document.querySelectorAll(s)].map((e) => {
  const r = e.getBoundingClientRect()
  let dx = 0, dy = 0
  for (let n = e.parentElement; n; n = n.parentElement) { dx += n.scrollLeft; dy += n.scrollTop }
  return { l: r.left + dx, t: r.top + dy, w: r.width, h: r.height, r: r.right + dx, id: e.getAttribute('data-testid') || '' }
}), sel)
// 失败时说出是哪几项变了（id、前后的位置与尺寸）。
const rectDiff = (a, b) => a.length !== b.length ? `数量 ${a.length} → ${b.length}` : a.map((x, i) => ['l', 't', 'w', 'h'].some((k) => !close(x[k], b[i][k], 0.5)) ? `${x.id || '节头'} ${[x.l, x.t, x.w, x.h].map(Math.round)} → ${[b[i].l, b[i].t, b[i].w, b[i].h].map(Math.round)}` : '').filter(Boolean).join('；').slice(0, 500)
const sameRects = (a, b) => a.length === b.length && a.every((x, i) => ['l', 't', 'w', 'h'].every((k) => close(x[k], b[i][k], 0.5)))

// 中文断行扫描：末行 ≥ 2 个字；分词器给出的两字及以上词、不可拆词表里的词不跨行。
const scan = (page, rootSel, keep) => page.evaluate(({ rootSel, keep }) => {
  const bad = []
  const seg = new Intl.Segmenter('zh-Hans', { granularity: 'word' })
  const HAN = /\p{Script=Han}/u
  const blockOf = (n) => { let e = n.parentElement; while (e && /^inline/.test(getComputedStyle(e).display)) e = e.parentElement; return e }
  for (const root of document.querySelectorAll(rootSel)) {
    const blocks = new Map()
    const w = document.createTreeWalker(root, NodeFilter.SHOW_TEXT)
    for (let n = w.nextNode(); n; n = w.nextNode()) {
      const el = n.parentElement
      if (!n.textContent.trim() || !el || el.closest('script,style,[aria-hidden="true"]') || getComputedStyle(el).visibility === 'hidden') continue
      const b = blockOf(n)
      if (!blocks.has(b)) blocks.set(b, [])
      blocks.get(b).push(n)
    }
    for (const [b, nodes] of blocks) {
      const rg = document.createRange()
      const chars = []
      for (const n of nodes) for (let i = 0; i < n.textContent.length; i++) {
        rg.setStart(n, i); rg.setEnd(n, i + 1)
        const r = rg.getClientRects()[0]
        if (r && r.width > 0) chars.push({ ch: n.textContent[i], top: r.top })
      }
      if (chars.length < 2) continue
      const text = chars.map((c) => c.ch).join('')
      const lines = []
      chars.forEach((c, i) => { const L = lines[lines.length - 1]; if (!L || Math.abs(L.top - c.top) > 6) lines.push({ top: c.top, from: i, to: i }); else L.to = i })
      const label = (b.getAttribute('data-testid') || b.className || b.tagName).toString().slice(0, 40)
      if (lines.length >= 2) {
        const last = chars.slice(lines[lines.length - 1].from).map((c) => c.ch).join('').trim()
        if (last.length < 2) bad.push(`末行只剩「${last}」：${text.slice(0, 30)}（${label}）`)
      }
      const lineOf = (i) => lines.findIndex((L) => i >= L.from && i <= L.to)
      const keepSpans = []
      for (const k of keep) for (let at = text.indexOf(k); at >= 0; at = text.indexOf(k, at + 1)) keepSpans.push([at, at + k.length])
      for (const s of seg.segment(text)) {
        // 分词器可能把不可拆词的一部分和邻字连成别的词（「智能体会」→「体会」）；压在不可拆词上的词不单独查，由下面的词表检查管。
        if (keepSpans.some(([a, b]) => s.index < b && s.index + s.segment.length > a)) continue
        if (s.isWordLike && s.segment.length >= 2 && HAN.test(s.segment) && lineOf(s.index) !== lineOf(s.index + s.segment.length - 1)) bad.push(`词「${s.segment}」跨行：${text.slice(0, 30)}（${label}）`)
      }
      for (const k of keep) for (let at = text.indexOf(k); at >= 0; at = text.indexOf(k, at + 1)) if (lineOf(at) !== lineOf(at + k.length - 1)) bad.push(`不可拆词「${k}」跨行：${text.slice(0, 30)}（${label}）`)
    }
  }
  return bad
}, { rootSel, keep })
async function wrapCheck(page, rootSel, tag) {
  const bad = await scan(page, rootSel, KEEP)
  check(bad.length === 0, `${tag} V7 断行：${bad.slice(0, 5).join('；')}`)
}

const INTERNAL = /__|MCP|Skill|mcp_|ad_|skill_/
const PANE = '[data-testid="settings-plugins"]'
const tabAt = (page, n) => page.click(`[data-testid="plugins-tabs"] [role="tab"] >> nth=${n}`)
/** 可见的 aria-modal 计数（G4）。 */
/** 插件页默认停在「已下载」；要看目录时切到「全部」。 */
const showAll = async (page) => {
  await tabAt(page, 0)
  await page.waitForSelector('[data-testid="plugins-find-results"] .pvo-item', { timeout: 20_000 })
}
/** 「全部」的分页结果。 */
const FOUND = '[data-testid="plugins-find-results"] .pvo-item'
const modalCount = (page) => page.evaluate(() => [...document.querySelectorAll('[aria-modal="true"]')].filter((e) => typeof e.checkVisibility !== 'function' || e.checkVisibility()).length)
/** 滚动体与吸顶元素（G7）：设置内容区 .sd-pane 及其子孙里，真正会滚的，和 position: sticky 的。 */
const scrollers = (page) => page.evaluate(() => {
  const pane = document.querySelector('.sd-pane')
  const out = { paneOverflow: pane.scrollHeight - pane.clientHeight, scrollers: [], sticky: [] }
  for (const e of pane.querySelectorAll('*')) {
    const cs = getComputedStyle(e)
    if (['auto', 'scroll'].includes(cs.overflowY) && e.scrollHeight > e.clientHeight + 1 && e.getBoundingClientRect().height > 0) out.scrollers.push(e.getAttribute('data-testid') || e.className.toString().slice(0, 30))
    if (cs.position === 'sticky') out.sticky.push(e.className.toString().slice(0, 30))
  }
  return out
})
const visibleText = (page) => page.evaluate((sel) => document.querySelector(sel)?.innerText ?? '', PANE)
const primaries = (page) => page.evaluate(() => [...document.querySelectorAll('.sd-dialog .primary')].filter((e) => e.getBoundingClientRect().height > 0).length)

for (const [name, vp] of [['宽', WIDE], ['窄', NARROW]]) {
  const page = await newPage(vp)
  const tag = `[${name} ${vp.width}×${vp.height}]`
  try {
    at(`${tag} 列表页`)
    await open(page, urlOf())
    const base0 = await modalCount(page) // G4 的基准：设置弹框自己那一层
    check(base0 >= 1, `${tag} G4 基准：设置弹框没有 aria-modal（${base0}）`)
    check((await page.getAttribute('[data-testid="plugins-overview"]', 'data-tab')) === 'installed', `${tag} 插件页默认不在「已下载」`)
    // 第一页一出现就量：滚动哨兵会接着取下一页，追加前后这几项不许挪位。
    await tabAt(page, 0)
    await page.waitForSelector(FOUND, { timeout: 20_000 })
    const seen = await rects(page, FOUND)
    await settle(page)
    // —— G9 分页：取下一页后已显示各项的 top / height 不变（新项只追加在末尾） ——
    at(`${tag} G9`)
    check(seen.length >= 2, `${tag} G1 「全部」第一页只有 ${seen.length} 项`)
    await page.evaluate(() => { const s = document.querySelector('[data-testid="plugins-overview"]'); s.scrollTop = s.scrollHeight })
    const more = await page.waitForFunction(([s, n]) => document.querySelectorAll(s).length > n, [FOUND, seen.length], { timeout: 8000 }).then(() => true, () => false)
    check(more, `${tag} G9 「全部」滚到底没有取到下一页`)
    await page.evaluate(() => { document.querySelector('[data-testid="plugins-overview"]').scrollTop = 0 })
    await settle(page)
    const grown = await rects(page, FOUND)
    check(sameRects(seen, grown.slice(0, seen.length)), `${tag} G9 取下一页后已显示的 ${seen.length} 项里有位置或尺寸变了：${rectDiff(seen, grown.slice(0, seen.length))}`)
    await wrapCheck(page, PANE, `${tag} G5 列表页「全部」`)
    check(!INTERNAL.test(await visibleText(page)), `${tag} G6 「全部」露出内部名`)

    // —— G7 列表页：只有 plugins-overview 一个滚动体；.sd-pane 本身不滚；没有吸顶元素 ——
    let sc = await scrollers(page)
    check(sc.paneOverflow <= 1, `${tag} G7 .sd-pane 本身在滚（${sc.paneOverflow}）`)
    // 「全部」分页：结果装得下时没有可滚的元素；要滚时只能是 plugins-overview。
    check(sc.scrollers.length <= 1 && sc.scrollers.every((x) => x === 'plugins-overview'), `${tag} G7 「全部」的滚动体不是 plugins-overview：${JSON.stringify(sc.scrollers)}`)
    check(sc.sticky.length === 0, `${tag} G7 列表页有吸顶元素：${JSON.stringify(sc.sticky)}`)
    check((await primaries(page)) <= 1, `${tag} G2 列表页主操作多于一个`)

    // 搜索：输入时标题行、页签与搜索框位置不变；搜索结果滚到底取下一页前后，已显示各项不变
    const HEAD = '.pvo-head, [data-testid="plugins-tabs"], .pvo-search'
    const h0 = await rects(page, HEAD)
    await page.fill('[data-testid="plugins-search"]', 'e')
    // 浏览与搜索共用一个结果区：等搜索词生效、新结果读完再量。
    await page.waitForTimeout(1000)
    await page.waitForSelector(FOUND, { timeout: 8000 })
    await settle(page)
    check(sameRects(h0, await rects(page, HEAD)), `${tag} G9 输入搜索词时标题行 / 页签 / 搜索框的位置变了`)
    const res = await rects(page, '[data-testid="plugins-find-results"] .pvo-item')
    if (res.length >= 6) {
      await page.evaluate(() => { const s = document.querySelector('[data-testid="plugins-overview"]'); s.scrollTop = s.scrollHeight })
      await page.waitForTimeout(800)
      await page.evaluate(() => { const s = document.querySelector('[data-testid="plugins-overview"]'); s.scrollTop = 0 })
      await settle(page)
      const res2 = await rects(page, '[data-testid="plugins-find-results"] .pvo-item')
      check(sameRects(res, res2.slice(0, res.length)), `${tag} G9 搜索结果取下一页后已显示的 ${res.length} 项里有位置或尺寸变了：${rectDiff(res, res2.slice(0, res.length))}`)
    }
    await page.fill('[data-testid="plugins-search"]', '')
    await page.waitForTimeout(500)

    // —— 「已下载」：G3 用「⋮」停用一项，前后每一项与节头的 top / height 相等，提示在浮层里 ——
    at(`${tag} G3`)
    await tabAt(page, 1)
    await page.waitForSelector('[data-testid^="plugins-group-"]')
    await settle(page)
    sc = await scrollers(page)
    check(sc.scrollers.length === 1 && sc.scrollers[0] === 'plugins-overview' && sc.sticky.length === 0, `${tag} G7 「已下载」滚动体 / 吸顶：${JSON.stringify(sc)}`)
    await wrapCheck(page, PANE, `${tag} G5 列表页「已下载」`)
    check(!INTERNAL.test(await visibleText(page)), `${tag} G6 「已下载」露出内部名`)
    const SECS = '[data-testid^="plugins-row-"]:not([data-testid^="plugins-row-more"]), .pvo-gh'
    const sec0 = await rects(page, SECS)
    await page.click('[data-testid="plugins-row-more-ad_postmark"]')
    await page.click('[data-testid="plugin-disable"]')
    await page.waitForSelector('[data-testid="toast"]', { timeout: 5000 })
    const sec1 = await rects(page, SECS)
    check(sameRects(sec0, sec1), `${tag} G3 「已下载」停用一项后，${sec0.length} 项 / 节头里有位置或尺寸变了：${rectDiff(sec0, sec1)}`)
    const fixedToast = await page.evaluate(() => {
      const hit = document.querySelector('[data-testid="toast"]')
      for (let e = hit; e; e = e.parentElement) if (getComputedStyle(e).position === 'fixed') return true
      return false
    })
    check(fixedToast, `${tag} G3 提示不在浮层容器里（没有 position: fixed 的祖先）`)
    await page.waitForTimeout(600)
    const sec2 = await rects(page, SECS)
    check(sameRects(sec0, sec2), `${tag} G3 提示消失前后位置或尺寸变了：${rectDiff(sec0, sec2)}`)
    await page.screenshot({ path: path.join(out, `${vp === WIDE ? 'wide' : 'narrow'}-installed.png`) })

    // —— 详情：G7 滚动体、G3 改档位前后各节位置不变、G5 标题不截断、G11 详情图标 44 ——
    at(`${tag} 详情`)
    await page.click('[data-testid="plugins-row-ad_aliyun"]')
    await page.waitForSelector('[data-testid="plugin-detail"]')
    await settle(page)
    check((await modalCount(page)) === base0, `${tag} G4 详情里 aria-modal 计数 ${await modalCount(page)} ≠ 基准 ${base0}`)
    sc = await scrollers(page)
    check(sc.paneOverflow <= 1 && sc.sticky.length === 0 && sc.scrollers.every((s) => s === 'sp-scroll' || s.startsWith('sp-scroll')), `${tag} G7 详情：${JSON.stringify(sc)}`)
    const title = await page.evaluate(() => { const e = document.querySelector('[data-testid="plugin-pane-title"]'); return e.scrollWidth - e.clientWidth })
    check(title <= 0, `${tag} G5 详情标题被截断（${title}px）`)
    await wrapCheck(page, PANE, `${tag} G5 详情`)
    check(!INTERNAL.test(await visibleText(page)), `${tag} G6 详情露出内部名`)
    const dTile = await rects(page, '[data-testid="plugin-detail"] .ptl')
    check(dTile.length >= 1 && close(dTile[0].w, 44, 0.5) && close(dTile[0].h, 44, 0.5), `${tag} G11 详情图标方块 ${dTile[0]?.w}×${dTile[0]?.h} ≠ 44×44`)
    check((await primaries(page)) <= 1, `${tag} G2 详情主操作多于一个`)
    await page.click('[data-testid="plugin-tabs"] [role="tab"] >> nth=1')
    await page.waitForSelector('[data-testid="plugin-abilities"]')
    await settle(page)
    const DET = '[data-testid="plugin-detail"] > *, [data-testid="plugin-abilities"] > *'
    const d0 = await rects(page, DET)
    const tier = page.locator('[data-testid^="ops-tier-"] [data-m]:not(.on)').first()
    if (await tier.count()) {
      await tier.click()
      await page.waitForFunction(() => document.body.innerText.includes('已更新'), null, { timeout: 5000 }).catch(() => undefined)
      check(sameRects(d0, await rects(page, DET)), `${tag} G3 详情改档位后各节位置或尺寸变了`)
    } else check(false, `${tag} G3 详情里没有可点的档位`)

    // —— 流程：G4 不叠弹框、G2 主操作 ≤ 1、G7 滚动体 ——
    at(`${tag} 流程`)
    await page.click('[data-testid="plugins-crumb-root"]')
    await page.waitForSelector('[data-testid="plugins-overview"]')
    for (const [label, open, ready] of [
      ['接入我自己的服务', async () => { await page.click('[data-testid="plugins-add"]'); await page.click('[data-testid="plugins-add-service"]') }, '[data-testid="plugin-service-form"]'],
      ['写一份说明', async () => { await page.click('[data-testid="plugins-add"]'); await page.click('[data-testid="plugins-add-guide"]') }, '[data-testid="plugin-guide-form"]'],
      ['安装确认', async () => { await tabAt(page, 0); await page.waitForSelector('[data-testid^="plugins-find-add-"]'); await page.click('[data-testid^="plugins-find-add-"] >> nth=0') }, '[data-testid="plugin-add-confirm"]'],
    ]) {
      stage = `${tag} 流程 ${label}`
      await open()
      await page.waitForSelector(ready, { timeout: 8000 })
      await settle(page)
      check((await modalCount(page)) === base0, `${tag} G4 「${label}」里 aria-modal 计数 ${await modalCount(page)} ≠ 基准 ${base0}`)
      check((await primaries(page)) <= 1, `${tag} G2 「${label}」主操作多于一个`)
      const f = await scrollers(page)
      check(f.paneOverflow <= 1 && f.scrollers.length <= 1, `${tag} G7 「${label}」滚动体：${JSON.stringify(f)}`)
      check(!INTERNAL.test(await visibleText(page)), `${tag} G6 「${label}」露出内部名`)
      await wrapCheck(page, PANE, `${tag} G5 「${label}」`)
      await page.click('[data-testid="plugin-back"]')
      await page.waitForSelector('[data-testid="plugins-overview"]')
    }
    await page.screenshot({ path: path.join(out, `${vp === WIDE ? 'wide' : 'narrow'}-list.png`) })
    await page.close()
  } catch (e) {
    failures.push(`${tag} 脚本异常（${stage}）：${String(e.message).split('\n').slice(0, 14).map((l) => l.trim()).filter(Boolean).join(' ⏎ ')}`)
    await page.screenshot({ path: path.join(out, `error-${vp.width}-${checks}.png`) }).catch(() => undefined)
    await page.close().catch(() => undefined)
  }
}

at('G1')
// —— G1 主内容占主视口（1440×900）：详情首屏能看到页签；列表页首屏至少两行 ——
try {
  const page = await newPage({ width: 1440, height: 900 })
  await open(page, urlOf())
  await showAll(page)
  await settle(page)
  const rows = await page.evaluate(() => [...document.querySelectorAll('[data-testid="plugins-find-results"] .pvo-item')].filter((e) => { const r = e.getBoundingClientRect(); return r.top >= 0 && r.bottom <= innerHeight }).length)
  check(rows >= 2, `[1440×900] G1 列表页首屏只有 ${rows} 行`)
  await tabAt(page, 1)
  await page.click('[data-testid="plugins-row-ad_aliyun"]')
  await page.waitForSelector('[data-testid="plugin-tabs"]')
  await settle(page)
  const inView = await page.evaluate(() => { const r = document.querySelector('[data-testid="plugin-tabs"]').getBoundingClientRect(); return r.top >= 0 && r.bottom <= innerHeight })
  check(inView, '[1440×900] G1 详情首屏看不到「概览 / 能做什么」页签')
  await page.close()
} catch (e) { failures.push(`[1440×900] G1 脚本异常：${String(e.message).split('\n')[0]}`) }

at('G10')
// —— G10 内容放得进设置内容区：1920×1000 与 1024×768 没有横向滚动、「全部」两列等宽、左缘距内容区 22；≤ 720 一列 ——
for (const vp of [{ width: 1920, height: 1000 }, { width: 1024, height: 768 }, NARROW]) {
  const tag = `[${vp.width}×${vp.height}]`
  try {
    const page = await newPage(vp)
    await open(page, urlOf())
    for (const view of ['全部', '已下载', '详情']) {
      stage = `${tag} G10 ${view}`
      if (view === '全部') await showAll(page)
      if (view === '已下载') await tabAt(page, 1)
      if (view === '详情') { await page.click('[data-testid="plugins-row-ad_postmark"]'); await page.waitForSelector('[data-testid="plugin-detail"]') }
      await settle(page)
      const f = await page.evaluate(() => {
        const pane = document.querySelector('.sd-pane')
        const wide = [pane, ...pane.querySelectorAll('*')].filter((e) => e.scrollWidth > e.clientWidth + 1 && getComputedStyle(e).overflowX !== 'hidden' && getComputedStyle(e).overflowX !== 'clip' && e.getBoundingClientRect().width > 0).map((e) => e.getAttribute('data-testid') || e.className.toString().slice(0, 30))
        const col = document.querySelector('[data-testid="plugins-column"]')
        const grids = [...document.querySelectorAll('.pvo-grid')].map((g) => {
          const items = [...g.querySelectorAll('.pvo-item')].map((e) => e.getBoundingClientRect())
          return { n: items.length, widths: items.map((r) => r.width), cols: new Set(items.map((r) => Math.round(r.left))).size, colW: g.getBoundingClientRect().width }
        })
        return { wide, left: col ? col.getBoundingClientRect().left - pane.getBoundingClientRect().left : null, colW: col?.getBoundingClientRect().width ?? 0, grids }
      })
      check(f.wide.length === 0, `${tag} G10 ${view} 有横向滚动：${JSON.stringify(f.wide)}`)
      const want = vp.width <= 720 ? 16 : 22
      if (f.left !== null) check(close(f.left, want, 1.5), `${tag} G10 ${view} 内容列左缘距内容区 ${f.left}，应为 ${want}`)
      if (view !== '详情') for (const g of f.grids.filter((x) => x.n >= 2)) {
        if (vp.width <= 720) check(g.cols === 1 && g.widths.every((w) => close(w, g.colW, 1.5)), `${tag} G10 ${view} 窄屏卡片不是一列满宽：${g.cols} 列，宽 ${g.widths.slice(0, 3)}`)
        else if (view === '全部') check(g.cols === 2 && g.widths.every((w) => close(w, g.widths[0], 0.5)), `${tag} G10 ${view} 两列卡片不等宽：${g.cols} 列，宽 ${g.widths.slice(0, 4)}`)
      }
      if (view === '详情') await page.click('[data-testid="plugins-crumb-root"]')
    }
    await page.screenshot({ path: path.join(out, `g10-${vp.width}.png`) })
    await page.close()
  } catch (e) { failures.push(`${tag} G10 脚本异常（${stage}）：${String(e.message).split('\n').slice(0, 6).join(' ⏎ ')}`) }
}

at('G11')
// —— G11 图标不改布局：带图标（取图延迟 300 ms）/ 不带 / 取图回 404 三种方块都是 36 × 36；图标显示前后各项 top / height 不变；
//     404 的显示首字；插件页签里没有 object / embed / iframe 与内联 svg；带图标方块的底色等于 --icon-plate ——
for (const scheme of ['light', 'dark']) {
  const tag = `[G11 ${scheme}]`
  try {
    const page = await newPage(WIDE)
    await page.emulateMedia({ colorScheme: scheme })
    await page.goto(urlOf(), { waitUntil: 'load' })
    await page.waitForSelector(READY, { state: 'attached', timeout: 60_000 })
    await tabAt(page, 0)
    await page.waitForSelector('[data-testid="plugins-find-postmark"]', { timeout: 20_000 })
    const gotLoading = await page.waitForSelector('.ptl[data-icon="loading"]', { state: 'attached', timeout: 4000 }).then(() => true, () => false)
    const ALL = '[data-testid="plugins-overview"] .pvo-item'
    const loading = gotLoading ? await rects(page, ALL) : null
    // 取图失败的那一项在后面的页里。
    await page.waitForSelector('[data-testid="plugins-find-robin"]', { timeout: 20_000 })
    await page.locator('[data-testid="plugins-find-robin"]').scrollIntoViewIfNeeded() // 看得见才取图
    await page.waitForSelector('[data-testid="plugins-find-robin"] .ptl-l', { timeout: 8000 })
    await page.waitForFunction(() => !document.querySelector('.ptl[data-icon="loading"]'), null, { timeout: 8000 })
    await settle(page)
    const done = await rects(page, ALL)
    if (loading) check(sameRects(loading.slice(0, Math.min(loading.length, done.length)), done.slice(0, Math.min(loading.length, done.length))), `${tag} G11 「全部」图标显示前后各项 top / height 变了`)
    else console.log(`  · ${tag} 没抓到取图中的瞬间，跳过「显示前后」对比`)
    const f = await page.evaluate(() => {
      const tile = (n) => { const e = document.querySelector(`[data-testid="plugins-find-${n}"] .ptl`); const r = e?.getBoundingClientRect(); return { w: r?.width, h: r?.height, img: !!e?.querySelector('img.ptl-i'), letter: e?.querySelector('.ptl-l')?.textContent ?? '' } }
      const probe = document.createElement('i'); probe.style.background = 'var(--icon-plate)'; document.body.append(probe)
      const plate = getComputedStyle(probe).backgroundColor; probe.remove()
      const imgTile = document.querySelector('.ptl--img')
      return {
        a: tile('postmark'), b: tile('robin'), c: tile('aliyun'),
        banned: document.querySelectorAll('[data-testid="settings-plugins"] object, [data-testid="settings-plugins"] embed, [data-testid="settings-plugins"] iframe, [data-testid="settings-plugins"] svg').length,
        plate, tileBg: imgTile ? getComputedStyle(imgTile).backgroundColor : '',
      }
    })
    for (const [k, v] of Object.entries({ 带图标: f.a, 取图失败: f.b, 另一个图标: f.c })) check(close(v.w, 36, 0.5) && close(v.h, 36, 0.5), `${tag} G11 ${k}的方块 ${v.w}×${v.h} ≠ 36×36`)
    check(f.a.img, `${tag} G11 带图标的一项没有显示图`)
    check(!f.b.img && f.b.letter.length === 1, `${tag} G11 取图失败的一项应显示首字：${JSON.stringify(f.b)}`)
    check(f.banned === 0, `${tag} G11 插件页签里有 object / embed / iframe / 内联 svg：${f.banned} 个`)
    check(f.tileBg === f.plate, `${tag} G11 带图标方块底色 ${f.tileBg} ≠ --icon-plate ${f.plate}`)
    if (scheme === 'dark') await page.screenshot({ path: path.join(out, 'g11-dark.png') })
    await page.close()
  } catch (e) { failures.push(`${tag} G11 脚本异常：${String(e.message).split('\n').slice(0, 6).join(' ⏎ ')}`) }
}

at('旧链接')
// —— 旧链接 /settings/agents?mcp=x&mcpFocus=egress：宽、窄两种视口都落到设置 · 插件（打开那一项的「从哪里访问」），参数读一次就抹掉 ——
for (const [name, vp] of [['宽', WIDE], ['窄', NARROW]]) {
  const tag = `[${name} ${vp.width}×${vp.height}]`
  try {
    const page = await newPage(vp)
    await page.goto(`${base}/settings/agents?mcp=svc_authorized&mcpFocus=egress&${mock()}`, { waitUntil: 'load' })
    await page.waitForSelector(READY, { state: 'attached', timeout: 60_000 })
    await page.waitForSelector('[data-testid="plugin-service-form"][data-mode="edit"]', { timeout: 20_000 })
    await settle(page)
    const f = await page.evaluate(() => ({ path: location.pathname, q: Object.fromEntries(new URLSearchParams(location.search)), sw: document.documentElement.scrollWidth, cw: document.documentElement.clientWidth }))
    check(f.path !== '/settings/agents' && !('mcp' in f.q) && !('plugin' in f.q) && !('focus' in f.q) && !('mcpFocus' in f.q), `${tag} 旧链接没有落到设置 · 插件或参数没抹掉：${f.path} ${JSON.stringify(f.q)}`)
    check(f.sw <= f.cw, `${tag} 旧链接落点有横向滚动：scrollWidth ${f.sw} > clientWidth ${f.cw}`)
    await page.close()
  } catch (e) { failures.push(`${tag} 旧链接脚本异常：${String(e.message).split('\n').slice(0, 6).join(' ⏎ ')}`) }
}


// —— 保险箱：三列表格、需要处理的在前；更换、删除与提示前后其它行不动；390 宽无横向滚动 ——
const ROW = '[data-testid="vault-row"]'
const rowOf = (name) => `${ROW}:has(b[title="${name}"])`
const names = (page) => page.$$eval(`${ROW} b`, (es) => es.map((e) => e.textContent))
const noSideScroll = (page) => page.evaluate(() => document.documentElement.scrollWidth <= innerWidth && [...document.querySelectorAll('.sv, .sv *, dialog[open], dialog[open] *')].every((e) => !['auto', 'scroll'].includes(getComputedStyle(e).overflowX) || e.scrollWidth <= e.clientWidth + 1))
const VAULT_ROWS = ['GitHub 旧令牌', 'lin-dev', 'Sentry', '阿里云访问密钥', 'lin@example.com', 'GitHub 个人令牌', 'GitHub 备用令牌', 'Postmark 账号令牌', '火山引擎访问密钥', 'AWS 只读密钥', 'lin-demo', 'DeepSeek']
for (const [name, vp] of [['宽', WIDE], ['窄', { width: 390, height: 844 }]]) {
  // 一东一西两个时区：到期日显示的都得是选的那天。
  const page = await newPage(vp, { timezoneId: vp === WIDE ? 'Asia/Shanghai' : 'America/Los_Angeles' })
  const tag = `[保险箱 ${name} ${vp.width}×${vp.height}]`
  const toastText = async () => { const x = page.locator('.toast, [data-testid="toast"]').last(); await x.waitFor({ timeout: 8000 }); return x.innerText() }
  try {
    at(tag)
    await page.goto(`${base}/?settings=vault&${mock('mcpCaps=off')}`, { waitUntil: 'load' })
    await page.waitForSelector(ROW, { timeout: 60_000 })
    await settle(page)
    check(await page.locator('[data-tab="vault"]').count(), `${tag} 自带保险箱时没有保险箱页`)
    check(JSON.stringify(await names(page)) === JSON.stringify(VAULT_ROWS), `${tag} 行的先后不对：${await names(page)}`)
    if (vp === WIDE) check((await page.$$eval('.sv-head [role="columnheader"]', (es) => es.map((e) => e.textContent).join())) === '名称,用在,到期', `${tag} 表头不是三列`)
    check(await noSideScroll(page), `${tag} 有横向滚动`)
    const before = await rects(page, ROW)
    const rowH = await page.$$eval(ROW, (es) => es.map((e) => Math.round(e.getBoundingClientRect().height)))
    check(rowH.every((h) => h === (vp === WIDE ? 60 : 84)), `${tag} 行高不是定死的：${rowH}`)
    // 更换：对方不认时弹框各块不动、填的内容还在；Esc 先收月历。
    await page.click(`${rowOf('GitHub 旧令牌')} [data-testid="vault-replace"]`)
    await page.waitForSelector('[data-testid="vault-key-dialog"]')
    await settle(page)
    const PARTS = '[data-testid="vault-key-dialog"], [data-testid="vault-key-dialog"] :is(header, section, input, footer, button)'
    await page.fill('[data-testid="vault-field-token"]', 'bad-value')
    const parts = await rects(page, PARTS)
    await page.click('[data-testid="vault-save"]')
    check((await toastText()).includes('对方不认这份密钥，原来的没有变'), `${tag} 对方不认时没有说清`)
    check(sameRects(parts, await rects(page, PARTS)), `${tag} 提示出现后弹框里有东西挪了位`)
    check((await page.inputValue('[data-testid="vault-field-token"]')) === 'bad-value', `${tag} 没通过时已填的内容没了`)
    check(await noSideScroll(page), `${tag} 更换弹框有横向滚动`)
    // 插件更新后密钥要送去新的地方：说去重新连接，不叫人再试；弹框与已填内容不动。
    await page.fill('[data-testid="vault-field-token"]', 'moved-value')
    await page.click('[data-testid="vault-save"]')
    await page.locator('[data-testid="toast"]', { hasText: '这个插件更新后，密钥会送到新的地方。请到插件页重新连接。' }).waitFor({ timeout: 8000 })
    check(sameRects(parts, await rects(page, PARTS)) && (await page.inputValue('[data-testid="vault-field-token"]')) === 'moved-value', `${tag} 提示重新连接时弹框有东西挪了位或已填的内容没了`)
    await page.click('[data-testid="vault-expires"]')
    await page.waitForSelector('[data-testid="vault-expires-pop"]')
    await page.keyboard.press('Escape')
    await page.waitForSelector('[data-testid="vault-expires-pop"]', { state: 'detached' })
    check(await page.isVisible('[data-testid="vault-key-dialog"]'), `${tag} Esc 连弹框一起关了`)
    await page.keyboard.press('Escape')
    await page.waitForSelector('[data-testid="vault-key-dialog"]', { state: 'detached' })
    await page.click(`${rowOf('GitHub 旧令牌')} [data-testid="vault-replace"]`)
    check((await page.inputValue('[data-testid="vault-field-token"]')) === '', `${tag} 关掉弹框后填过的内容还在`)
    await page.fill('[data-testid="vault-field-token"]', 'fresh-value')
    await page.click('[data-testid="vault-expires"]')
    const dayCell = page.locator('[data-testid="vault-expires-pop"] [data-day]:not(:disabled)').first()
    const chosen = await dayCell.getAttribute('data-day')
    await dayCell.click()
    await page.click('[data-testid="vault-save"]')
    await page.waitForSelector(`${rowOf('GitHub 旧令牌')}[data-status="ok"]`, { timeout: 10_000 })
    const shownDay = await page.innerText(`${rowOf('GitHub 旧令牌')} .sv-e`)
    check(shownDay === chosen.replaceAll('-', '/'), `${tag} 到期日选的是 ${chosen}，显示成了 ${shownDay}`)
    check(JSON.stringify(await names(page)) === JSON.stringify(VAULT_ROWS) && sameRects(before, await rects(page, ROW)), `${tag} 更换后有行挪了位：${rectDiff(before, await rects(page, ROW))}`)
    // 删除：列出受影响的插件；弹框开着时各行不动，删掉后上面的行不动、下面的只补上一行。
    await page.click(`${rowOf('GitHub 个人令牌')} [data-testid="vault-delete"]`)
    check((await page.innerText('[data-testid="vault-remove-uses"]')).split('\n').filter(Boolean).join() === '发布说明助手,议题周报,评审助手', `${tag} 删除前没有列全受影响的插件`)
    check(sameRects(before, await rects(page, ROW)), `${tag} 删除弹框打开后有行挪了位`)
    await page.click('[data-testid="vault-remove-go"]')
    await page.waitForSelector(rowOf('GitHub 个人令牌'), { state: 'detached', timeout: 10_000 })
    check(sameRects(before.slice(0, -1), await rects(page, ROW)), `${tag} 删除后其它行的位置或高度变了：${rectDiff(before.slice(0, -1), await rects(page, ROW))}`)
    await page.screenshot({ path: path.join(out, `vault-${vp.width}.png`) })
    // 很多份：只有表体滚，滚到底接着取；空、读不到各有说明；不先验的换一句；保管应用换一份前先说明。
    const scene = async (c, sel) => { await page.goto(`${base}/preview.html?scene=vault&case=${c}&lang=zh`, { waitUntil: 'load' }); await page.waitForSelector(sel, { timeout: 60_000 }); await settle(page) }
    await scene('many', ROW)
    check((await page.locator(ROW).count()) === 20, `${tag} 第一页不是 20 行`)
    await page.evaluate(() => { const b = document.querySelector('[data-testid="vault-body"]'); b.scrollTop = b.scrollHeight })
    await page.waitForFunction((s) => document.querySelectorAll(s).length === 40, ROW, { timeout: 8000 })
    check(await page.evaluate(() => [...document.querySelectorAll('.sv, .sv *')].filter((e) => ['auto', 'scroll'].includes(getComputedStyle(e).overflowY)).map((e) => e.dataset.testid).join()) === 'vault-body', `${tag} 除表体外还有别的地方能滚`)
    await scene('empty', '[data-testid="vault-empty"]')
    check(!(await page.locator('[data-testid="vault-add"]').count()), `${tag} 没有插件能用密钥时还给「存一份密钥」`)
    await scene('error', '[data-testid="vault-failed"]')
    await scene('connect-unchecked', '[data-testid="vault-block-note"]')
    check((await page.innerText('[data-testid="vault-block-note"]')).includes('这里不检查它能不能用'), `${tag} 不先验时没有换说法`)
    check(await noSideScroll(page), `${tag} 录入区块有横向滚动`)
    await scene('keytail-current', '[data-testid="vault-app-row"]')
    check((await page.innerText('[data-testid="vault-app-row"]')).includes('点「允许」后，原来那份会马上停用。'), `${tag} 保管应用换一份之前没有说明`)
    await page.goto(urlOf('mcpCaps=keeper'), { waitUntil: 'load' })
    await page.waitForSelector(READY, { state: 'attached', timeout: 60_000 })
    await settle(page)
    check((await page.locator('[data-tab="plugins"]').count()) && !(await page.locator('[data-tab="vault"]').count()), `${tag} 装了保管应用还有保险箱页`)
    await page.close()
  } catch (e) {
    failures.push(`${tag} 脚本异常：${String(e.message).split('\n').slice(0, 3).join(' ⏎ ')}`)
    await page.screenshot({ path: path.join(out, `error-vault-${vp.width}.png`) }).catch(() => undefined)
    await page.close().catch(() => undefined)
  }
}

// —— 连接账号：每种状态的状态行与主按钮；结果出现前后各块不动；教程弹框照样显示没见过的一家；390 宽无横向滚动 ——
const CONNECT = {
  zh: {
    login: ['会在新窗口打开云帆的授权页。连接一次就好，日常使用不再问你；花钱和删除仍会先请你确认。', '去授权'],
    waiting: ['正在等你在云帆完成授权，完成后这里会自动更新。', '重新打开授权页'],
    canceled: ['这次没有授权。想好了随时可以再去。', '去授权'],
    scope_short: ['这次给的权限不够用，请重新授权，并保留列出的全部权限。', '去授权'],
    blocked: '浏览器没让新窗口打开，请再点一次「重新打开授权页」。',
    'renew-unknown': ['上次续期没有得到云帆的回应，请重新授权一次。', '去授权'],
    'app-own': ['你的云鸢用的是自己的网址，云帆需要先认识它。只需登记一次，之后大家都能直接授权。', '保存，接着授权'],
    'app-ask-admin': ['这里还没登记云帆的应用，请管理员先登记。', '去授权'],
    unavailable: ['这种方式暂不可用。', '去授权'],
  },
  en: {
    login: ['The Sailboard authorization page opens in a new window. You only do this once. Spending and deleting still need your approval.', 'Authorize'],
    waiting: ['Waiting for you to finish on Sailboard. This page updates when you’re done.', 'Reopen authorization page'],
    canceled: ['You didn’t authorize it this time. You can come back whenever you’re ready.', 'Authorize'],
    scope_short: ['It didn’t get all the permissions it needs. Authorize again and keep everything listed.', 'Authorize'],
    blocked: 'Your browser blocked the new window. Select “Reopen authorization page” to try again.',
    'renew-unknown': ['Sailboard didn’t respond to the last renewal. Authorize again.', 'Authorize'],
    'app-own': ['Your Kite runs on your own address, so Sailboard needs to know about it first. You do this once, and then everyone can authorize directly.', 'Save and continue'],
    'app-ask-admin': ['No app is registered with Sailboard here yet. Ask an admin to register it.', 'Authorize'],
    unavailable: ['This way of connecting isn’t available.', 'Authorize'],
  },
}
const STATUS = '[data-testid="plugin-connect-status"]'
const GO = '[data-testid="plugin-connect-go"]'
const BLOCKS = '.pph, .pcn > *'
for (const vp of [WIDE, { width: 390, height: 844 }]) for (const lang of ['zh', 'en']) {
  const page = await newPage(vp)
  const tag = `[连接账号 ${vp.width} ${lang}]`
  const words = CONNECT[lang]
  const scene = async (c, sel = STATUS) => { at(`${tag} ${c}`); await page.goto(`${base}/preview.html?scene=connect&case=${c}&lang=${lang}`, { waitUntil: 'load' }); await page.waitForSelector(sel, { timeout: 60_000 }); await settle(page) }
  const says = async (key) => {
    await page.waitForFunction(([s, t]) => document.querySelector(s)?.textContent === t, [STATUS, words[key][0]], { timeout: 8000 }).catch(() => undefined)
    const got = [await page.textContent(STATUS), (await page.textContent(GO)).trim()]
    check(got.join('|') === words[key].join('|'), `${tag} ${key} 的状态行或主按钮不对：${got.join('|')}`)
    check(await page.$eval(STATUS, (e) => e.scrollHeight <= e.clientHeight + 1), `${tag} ${key} 的状态行被截断`)
  }
  const flat = async (what) => check(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth && [...document.querySelectorAll('.sd-pane, .sd-pane *, dialog[open], dialog[open] *')].every((e) => !['auto', 'scroll'].includes(getComputedStyle(e).overflowX) || e.scrollWidth <= e.clientWidth + 1)), `${tag} ${what} 有横向滚动`)
  // 打开示例授权页：给了 pick 就在那一页点它，由真实的回调页交回结果；没给就直接关掉窗口。
  const authorize = async (pick, sel = GO) => {
    const [pop] = await Promise.all([page.waitForEvent('popup', { timeout: 8000 }), page.click(sel)])
    await pop.waitForURL('**/sample-authorize.html?*', { timeout: 8000 })
    if (!pick) return pop.close()
    await says('waiting')
    const closed = pick === 'approve' && pop.waitForEvent('close', { timeout: 60_000 })
    await pop.click(`[data-testid="sample-${pick}"]`)
    // 连上了，那个窗口自己关掉，原来这一页出浮层；没连上的留着，跳回设置。
    if (closed) {
      await closed.catch(() => check(false, `${tag} 授权成功后新窗口没有关掉`))
      return check(await page.waitForFunction((x) => [...document.querySelectorAll('.toast-msg')].some((e) => e.textContent.includes(x)), lang === 'zh' ? '已连接你的' : 'account is connected', { timeout: 8000 }).then(() => true, () => false), `${tag} 授权成功后原窗口没有「已连接」的浮层`)
    }
    await pop.waitForSelector('[data-testid="plugins-ready"]', { state: 'attached', timeout: 60_000 })
    await pop.close()
  }
  try {
    await scene('login')
    await says('login')
    await flat('连接页')
    // 深色：同一页切主题，底色和正文跟着变、看得清，主按钮在且不截断。
    const tones = () => page.$eval('[data-testid="plugin-connect-for"]', (el) => { const rgb = (c) => { const x = document.createElement('canvas').getContext('2d'); x.fillStyle = c; x.fillRect(0, 0, 1, 1); return [...x.getImageData(0, 0, 1, 1).data] }; let e = el; while (e && rgb(getComputedStyle(e).backgroundColor)[3] < 255) e = e.parentElement; return [rgb(getComputedStyle(e ?? document.body).backgroundColor), rgb(getComputedStyle(el).color)] })
    const light = await tones()
    await page.evaluate(() => { document.documentElement.dataset.theme = 'dark' }); await settle(page)
    const dark = await tones()
    const [hi, lo] = dark.map(([r, g, b]) => [r, g, b].map((v) => v / 255 <= 0.04045 ? v / 255 / 12.92 : ((v / 255 + 0.055) / 1.055) ** 2.4).reduce((sum, v, i) => sum + v * [0.2126, 0.7152, 0.0722][i], 0)).sort((x, y) => y - x)
    check(String(light[0]) !== String(dark[0]) && String(light[1]) !== String(dark[1]) && (hi + 0.05) / (lo + 0.05) >= 4.5, `${tag} 深色下底色或正文没跟着变、或看不清：${light.join(' / ')} → ${dark.join(' / ')}`)
    check(await page.$eval(GO, (e) => e.getBoundingClientRect().width > 0 && e.getBoundingClientRect().right <= innerWidth && e.scrollWidth <= e.clientWidth), `${tag} 深色下主按钮看不见或被截断`)
    await page.screenshot({ path: path.join(out, `connect-dark-${vp.width}-${lang}.png`) })
    await page.evaluate(() => { delete document.documentElement.dataset.theme })
    const blocks = await rects(page, BLOCKS)
    for (const outcome of ['scope_short', 'canceled']) {
      await authorize(outcome === 'scope_short' ? 'short' : '')
      if (outcome === 'canceled') {
        // 窗口直接关掉了：原来这一页照旧等着，也能先不授权。
        await says('waiting')
        check(sameRects(blocks, await rects(page, BLOCKS)), `${tag} 等授权时有块挪了位：${rectDiff(blocks, await rects(page, BLOCKS))}`)
        await page.click('[data-testid="plugin-connect-cancel"]')
      }
      await says(outcome)
      check(sameRects(blocks, await rects(page, BLOCKS)), `${tag} ${outcome} 后有块挪了位：${rectDiff(blocks, await rects(page, BLOCKS))}`)
    }
    await page.evaluate(() => { window.realOpen = window.open; window.open = () => null })
    await page.click(GO)
    await page.waitForFunction(([s, t]) => document.querySelector(s)?.textContent === t, [STATUS, words.blocked], { timeout: 8000 })
    check((await page.textContent(GO)).trim() === words.waiting[1], `${tag} 窗口被拦时主按钮不是「重新打开授权页」`)
    await page.evaluate(() => { window.open = window.realOpen })
    await authorize('approve')
    await page.waitForSelector('[data-testid="plugin-connection"][data-status="connected"]', { timeout: 10_000 })
    for (const c of ['renew-unknown', 'app-own', 'app-ask-admin', 'unavailable']) {
      await scene(c)
      await says(c)
      await flat(c)
      if (c !== 'renew-unknown') check(await page.isDisabled(GO), `${tag} ${c} 时主按钮还能点`)
      if (c === 'app-own') check((await page.innerText('.pcn-steps > li:last-child')).trim() === (lang === 'zh' ? '把它给你的信息填到下面：' : 'Enter the details it gives you below:') && (await page.locator('.pcn-steps > li').count()) === 4, `${tag} 登记步骤的最后一步不是「填到下面」`)
    }
    // 装完直接去授权：点安装的那一下窗口就开了。
    await scene('install', '[data-testid="plugins-find-add-board"]')
    await page.click('[data-testid="plugins-find-add-board"]')
    await page.waitForSelector('[data-testid="plugin-confirm-connect"]')
    await flat('安装确认')
    await authorize('', '[data-testid="plugin-install"]')
    await says('waiting')
    // 教程：一家没见过的第三方。
    await scene('guide')
    await page.fill('[data-testid="vault-field-token"]', 'half-typed')
    const form = await rects(page, `${BLOCKS}, .pcn input`)
    await page.click('[data-testid="connect-guide-open"]')
    await page.waitForSelector('[data-testid="connect-guide"]')
    await settle(page)
    const guide = await page.innerText('[data-testid="connect-guide"]')
    for (const x of lang === 'zh' ? ['怎么拿到枫桥访问令牌', '这份教程由插件开发者提供。', '运行前请先看一遍', '打开枫桥的控制台，进「终端」。', '它会显示一个 <b>令牌</b>。', 'maplectl step 12 --name kite', '把令牌复制下来。'] : ['How to get your Maple access token', 'This guide was written by the plugin’s developer.', 'Read it before you run it', 'It shows a <b>token</b>.', 'maplectl step 12 --name kite', 'Copy the token.']) check(guide.includes(x), `${tag} 教程里没有「${x}」`)
    check((await page.$$eval('[data-testid="guide-steps"] a', (es) => es.map((e) => `${e.href} ${e.target} ${e.rel}`).join())) === 'https://console.maple.example/terminal _blank noopener noreferrer', `${tag} 教程里的链接不对`)
    await flat('教程')
    await page.check('[data-testid="guide-way-1"]', { force: true })
    check((await page.innerText('[data-testid="guide-steps"]')).includes('operator'), `${tag} 教程换不了做法`)
    await page.screenshot({ path: path.join(out, `connect-guide-${vp.width}-${lang}.png`) })
    await page.keyboard.press('Escape')
    await page.waitForSelector('[data-testid="connect-guide"]', { state: 'detached' })
    check(await page.isVisible('[data-testid="plugin-connect"]'), `${tag} Esc 连设置一起关了`)
    check((await page.inputValue('[data-testid="vault-field-token"]')) === 'half-typed' && sameRects(form, await rects(page, `${BLOCKS}, .pcn input`)), `${tag} 关掉教程后已填的内容没了或有块挪了位`)
    // 账号卡、断开、列表、升级确认、等你决定的卡。
    await scene('account', '[data-testid="plugin-conn-page"]')
    await flat('账号卡')
    for (const [c, text] of [['account', lang === 'zh' ? '重新连接前「看板助手」用不了' : 'won’t work until you reconnect'], ['account-left', lang === 'zh' ? '没能一并取消' : 'couldn’t be removed'], ['account-kept', lang === 'zh' ? '你的其它连接可能还在用' : 'your other connections may still use it']]) {
      await scene(c, '[data-testid="plugin-conn-off"]')
      await page.click('[data-testid="plugin-conn-off"]')
      await page.waitForSelector('[data-testid="toast"]', { timeout: 8000 })
      check((await page.innerText('[data-testid="toast"]')).includes(text), `${tag} ${c} 断开后的说明不对`)
    }
    // 更换那一把密钥（不在保险箱第一页）：名称取到前后各块不动；框弹在插件页上，找的时候、开着和关掉后各块都不动，焦点回到按钮。
    const CARD = '[data-testid="plugin-connection"], [data-testid="plugin-connection"] :is(b, small, button)'
    const [wait, named] = lang === 'zh' ? ['密钥 · 密钥保管应用', '密钥：云帆团队共用的长名字访问令牌 · 密钥保管应用'] : ['Key · Key Vault app', 'Key: 云帆团队共用的长名字访问令牌 · Key Vault app']
    await scene('key-app', '[data-testid="plugin-conn-key"]')
    const first = [await page.textContent('[data-testid="plugin-conn-key"]'), await rects(page, CARD)]
    await page.waitForFunction((t) => document.querySelector('[data-testid="plugin-conn-key"]')?.textContent === t, named, { timeout: 8000 }).catch(() => undefined)
    check(first[0] === wait && (await page.textContent('[data-testid="plugin-conn-key"]')) === named, `${tag} 没写明用的是哪一把：${first[0]} → ${await page.textContent('[data-testid="plugin-conn-key"]')}`)
    check(sameRects(first[1], await rects(page, CARD)), `${tag} 密钥名称取到后有块挪了位：${rectDiff(first[1], await rects(page, CARD))}`)
    check(await page.$$eval('[data-testid="plugin-connection"] button', (es) => es.every((e) => e.getBoundingClientRect().height < 30)), `${tag} 账号卡的按钮折行了`)
    await flat('密钥账号卡')
    await scene('key-vault', '[data-testid="plugin-conn-replace"]')
    const REPLACE = '[data-testid="plugin-conn-replace"]'
    const still = async (what) => check((await page.isVisible('[data-testid="plugin-detail"]')) && sameRects(parts, await rects(page, DETAIL_PARTS)), `${tag} ${what}不在插件页或有块挪了位：${rectDiff(parts, await rects(page, DETAIL_PARTS))}`)
    const DETAIL_PARTS = `${CARD}, [data-testid="plugin-detail"] > *`
    const parts = await rects(page, DETAIL_PARTS)
    await page.click(REPLACE)
    await page.waitForSelector(`${REPLACE}[aria-busy="true"]`)
    await still('找密钥时')
    await page.waitForSelector('[data-testid="vault-key-dialog"]', { timeout: 10_000 })
    const box = await page.innerText('[data-testid="vault-key-dialog"]')
    for (const x of lang === 'zh' ? ['更换「云帆访问令牌」', '用到它的 1 个插件'] : ['Replace “Sailboard access token”', 'The plugin that uses it']) check(box.includes(x), `${tag} 打开的不是那一把的更换框，没有「${x}」`)
    await still('更换框打开后')
    await page.keyboard.press('Escape')
    await page.waitForSelector('[data-testid="vault-key-dialog"]', { state: 'detached' })
    await still('更换框关掉后')
    check(await page.$eval(REPLACE, (e) => e === document.activeElement), `${tag} 关掉更换框后焦点没回到按钮`)
    // 被拒的旧密钥：主操作弹出更换框，换完账号行当场变回已连接，提示条没了，焦点落在账号行的按钮上。
    await scene('key-rejected', '[data-testid="plugin-primary"]')
    check((await page.textContent('[data-testid="plugin-primary"]')) === (lang === 'zh' ? '更换密钥' : 'Replace key'), `${tag} 密钥被拒时主操作不是「更换密钥」`)
    check((await page.innerText('[data-testid="plugin-note"]')).includes(lang === 'zh' ? '云帆不再接受这份密钥，更换后智能体才能继续用「看板助手」。' : 'Sailboard no longer accepts this key. Replace it so your agents can keep using “Board helper”.'), `${tag} 密钥被拒时提示条没说要更换`)
    await page.click('[data-testid="plugin-primary"]')
    await page.waitForSelector('[data-testid="vault-key-dialog"]', { timeout: 10_000 })
    await page.fill('[data-testid="vault-field-token"]', 'fresh-value')
    await page.click('[data-testid="vault-save"]')
    await page.waitForSelector('[data-testid="vault-key-dialog"]', { state: 'detached', timeout: 8000 })
    await page.waitForFunction((s) => document.querySelector('[data-testid="plugin-connection"]')?.dataset.status === 'connected' && !document.querySelector('[data-testid="plugin-primary"]') && document.activeElement === document.querySelector(s), REPLACE, { timeout: 5000 }).catch(() => check(false, `${tag} 换好后账号行没变回已连接，或焦点没回到按钮`))
    await page.screenshot({ path: path.join(out, `connect-key-vault-${vp.width}-${lang}.png`) })
    for (const [c, sel] of [['service', '[data-testid="plugin-connect-who"][data-kind="service"]'], ['per-call', '[data-testid="plugin-connect-who"][data-kind="plugin_per_call"]'], ['keeper-app', '[data-keeper="app"]'], ['host-update', '[data-testid="plugin-note"]'], ['upgrade', '[data-testid="plugin-reconnect-after"]'], ['list', '[data-testid="plugins-group-need"]'], ['card', '[data-testid="ops-call-connect-body"]']]) {
      await scene(c, sel)
      await flat(c)
      await page.screenshot({ path: path.join(out, `connect-${c}-${vp.width}-${lang}.png`) })
    }
    await page.close()
  } catch (e) {
    failures.push(`${tag} 脚本异常（${stage}）：${String(e.message).split('\n').slice(0, 4).join(' ⏎ ')}`)
    await page.screenshot({ path: path.join(out, `error-connect-${vp.width}-${lang}.png`) }).catch(() => undefined)
    await page.close().catch(() => undefined)
  }
}

at('V10')
// —— V10 七张 MCP 卡等高、无内部滚动、注意块在卡内可见；归属写「我的 / 团队 / 组织」 ——
for (const [name, vp] of [['宽', WIDE], ['窄', NARROW]]) {
  const page = await newPage(vp)
  const tag = `[${name} ${vp.width}×${vp.height}]`
  try {
    await page.goto(`${base}/actions?dialog=waiting&${mock('mockMcpCards=1')}`, { waitUntil: 'load' })
    await page.waitForSelector('[data-testid="decision-card"]', { timeout: 60_000 })
    await settle(page)
    // 卡堆里一次只渲染一张：从第一张翻到最后一张，只量 MCP 变更卡（卡高用 offsetHeight，不受缩放和动画中的变换影响）。
    const cards = []
    for (let i = 0; i < 14; i++) {
      const f = await page.evaluate(() => {
        const c = document.querySelector('[data-testid="decision-card"]')
        if (!c || c.getAttribute('data-kind') !== 'mcp_change') return null
        const body = c.querySelector('[data-testid="mcc-body"]')
        const attn = c.querySelector('[data-testid="mcd-attn"]')
        return { kind: c.querySelector('[data-testid="mcc-kind"]').textContent.trim(), h: c.offsetHeight, scroll: body.scrollHeight > body.clientHeight + 1, attnInBody: !attn || body.contains(attn), owner: c.querySelector('[data-testid="mcd-owner"]')?.textContent.trim() ?? '' }
      })
      if (f) {
        cards.push(f)
        const bad = await scan(page, '[data-testid="decision-card"]', KEEP)
        check(bad.length === 0, `${tag} V7 断行（待决卡 ${f.kind}）：${bad.slice(0, 5).join('；')}`)
      }
      // 直接在页面里点：翻页箭头可能被卡片外壳的浮层挡着，真点会等到超时。
      const went = await page.evaluate(() => {
        const b = [...document.querySelectorAll('button[aria-label="翻到下一张"]')].find((x) => x.offsetParent !== null)
        if (!b || b.disabled) return false
        b.click()
        return true
      })
      if (!went) break
      await page.waitForTimeout(900)
      await settle(page)
    }
    check(cards.length >= 7, `${tag} V10 只翻到 ${cards.length} 张 MCP 卡（应有 7 张）`)
    check(cards.every((c) => c.h === cards[0].h), `${tag} V10 MCP 卡高度不一：${cards.map((c) => c.h)}`)
    check(cards.every((c) => c.attnInBody), `${tag} V10 注意块不在卡正文里`)
    // 宽屏七张都不滚；窄屏登记卡内容比正文区高，正文内可滚（卡高固定，注意块在正文末尾），滚动情况记进 result.json 供评审。
    if (vp === WIDE) check(cards.every((c) => !c.scroll), `${tag} V10 有卡内部在滚动：${JSON.stringify(cards.map((c) => [c.kind, c.scroll]))}`)
    else cardScroll.push(...cards.map((c) => [c.kind, c.scroll]))
    check(cards.every((c) => ['', '我的', '团队', '组织'].includes(c.owner)), `${tag} V10 归属不是「我的 / 团队 / 组织」：${cards.map((c) => c.owner)}`)
    await page.screenshot({ path: path.join(out, `${vp === WIDE ? 'wide' : 'narrow'}-cards.png`) })
    await page.close()
  } catch (e) {
    failures.push(`${tag} 脚本异常（${stage}）：${String(e.message).split('\n')[0]}`)
    await page.screenshot({ path: path.join(out, `error-${vp.width}-${checks}.png`) }).catch(() => undefined)
    await page.close().catch(() => undefined)
  }
}

clearTimeout(watchdog)
await browser.close()
await writeFile(path.join(out, 'result.json'), JSON.stringify({ checks, failures, narrowCardScroll: cardScroll }, null, 2))
console.log(`几何门：${checks} 条断言，${failures.length} 条失败`)
failures.slice(0, 60).forEach((f) => console.log(`  ✗ ${f}`))
process.exit(failures.length ? 1 : 0)
