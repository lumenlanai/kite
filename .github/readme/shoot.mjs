// README 截图：对开源版演示数据界面逐场景、逐语言拍原图，导出页面文字与终端文字，再在浏览器里合成到渐变底上。
// 在官方 Playwright 容器里运行（环境变量约定同 web/e2e/*.mjs）：
//   PLAYWRIGHT_CORE_MODULE=<playwright-core/index.mjs> BASE_URL=http://127.0.0.1:5761 \
//   node shoot.mjs --scenes all --scene-file scenes.json --compose compose.html --out <目录>
// <目录> 下要事先有 raw、out、text 三个子目录；本脚本只往里写文件。
import { readFile, writeFile } from 'node:fs/promises'
import path from 'node:path'
import { pathToFileURL } from 'node:url'

const { chromium } = await import(process.env.PLAYWRIGHT_CORE_MODULE)
const BASE = (process.env.BASE_URL || 'http://127.0.0.1:5761').replace(/\/+$/, '')
const arg = (name) => {
  const i = process.argv.indexOf(`--${name}`)
  return i > 0 ? process.argv[i + 1] : undefined
}
const sceneFile = arg('scene-file')
const composeFile = arg('compose')
const outDir = arg('out')
const want = arg('scenes') || 'all'
if (!sceneFile || !composeFile || !outDir) throw new Error('需要 --scene-file、--compose、--out')

const cfg = JSON.parse(await readFile(sceneFile, 'utf8'))
const wanted = want === 'all' ? null : new Set(want.split(','))
const shots = cfg.shots.filter((s) => !wanted || wanted.has(s.id))
if (!shots.length) throw new Error(`没有匹配的场景：${want}`)
const STEP_MS = 15_000
const TERM_MS = 15_000

// 页面里读终端缓冲区的全部行：演示模式下 TerminalView 把活的 xterm 实例按会话编号登记在 window.__KITE_MOCK_TERMS__（对象；也兼容数组、Set、Map）。
// 自包含函数：Playwright 把它的源码送进页面执行，不能引用外面的变量。
function termLinesInPage() {
  const reg = window.__KITE_MOCK_TERMS__
  const list = !reg ? [] : Array.isArray(reg) ? reg : reg instanceof Map ? [...reg.values()] : reg instanceof Set ? [...reg] : Object.values(reg)
  const lines = []
  for (const term of list) {
    const buf = term?.buffer?.active
    if (!buf) continue
    for (let i = 0; i < buf.length; i += 1) lines.push(buf.getLine(i)?.translateToString(true) ?? '')
  }
  return lines
}

// 页面文字：正文加所有可见元素的 title、alt、aria-label、placeholder 与输入框的值。
function pageTextInPage() {
  const parts = [document.body.innerText]
  for (const el of document.querySelectorAll('[title],[alt],[aria-label],[placeholder],input,textarea')) {
    if (typeof el.checkVisibility === 'function' && !el.checkVisibility()) continue
    for (const a of ['title', 'alt', 'aria-label', 'placeholder']) {
      const v = el.getAttribute(a)
      if (v) parts.push(v)
    }
    if (typeof el.value === 'string' && el.value) parts.push(el.value)
  }
  return parts.join('\n')
}

const locate = (page, lang, t) => (t.testid
  ? page.getByTestId(t.testid).first()
  : page.getByRole(t.role, { name: t.name[lang] }).first())

async function runSteps(page, lang, steps) {
  for (const s of steps) {
    if (s.click) await locate(page, lang, s.click).click({ timeout: STEP_MS })
    else if (s.waitFor) await locate(page, lang, s.waitFor).waitFor({ state: 'visible', timeout: STEP_MS })
    else if (s.scroll) await locate(page, lang, s.scroll).scrollIntoViewIfNeeded({ timeout: STEP_MS })
    else throw new Error(`不认识的步骤：${JSON.stringify(s)}`)
  }
}

// 页面不对外发请求：非本机的一律拦下，只记路径。
const blocked = new Set()
const isLocal = (url) => url.hostname === '127.0.0.1' || ['file:', 'data:', 'blob:', 'about:'].includes(url.protocol)
async function guardRequests(ctx) {
  await ctx.route('**/*', (route) => {
    const url = new URL(route.request().url())
    if (isLocal(url)) return route.continue()
    blocked.add(url.pathname)
    return route.abort()
  })
}

// 拍一个场景的一个设备：返回原图路径、页面文字、终端行。
async function capture(browser, shot, lang, device) {
  const spec = shot[device]
  const size = spec.viewport ?? cfg.viewports[device]
  const ctx = await browser.newContext({
    viewport: { width: size[0], height: size[1] },
    // A scene viewport matches its window in the composition, keeping captured pixels intact.
    deviceScaleFactor: spec.viewport ? cfg.scale : 2,
    locale: cfg.locales[lang],
    colorScheme: cfg.colorScheme,
    reducedMotion: 'reduce',
  })
  await guardRequests(ctx)
  const page = await ctx.newPage()
  const pageErrors = []
  page.on('pageerror', (e) => pageErrors.push(String(e.message || e).slice(0, 300)))
  page.on('console', (m) => { if (m.type() === 'error') pageErrors.push(m.text().slice(0, 300)) })
  const query = [cfg.baseQuery, spec.query].filter(Boolean).join('&')
  await page.goto(`${BASE}${spec.path}?${query}`, { waitUntil: 'domcontentloaded' })
  try {
    await runSteps(page, lang, spec.steps)
  } catch (err) {
    // 步骤失败时把页面当前状态打进日志（只有可见文字的开头和现有的 data-testid），便于排查。
    const state = await page.evaluate(() => ({
      url: location.pathname + location.search,
      text: document.body.innerText.replace(/\s+/g, ' ').slice(0, 500),
      ids: [...new Set([...document.querySelectorAll('[data-testid]')].map((e) => e.getAttribute('data-testid')))].filter((id) => !/^(ac-|nav-|history-|notify-)/.test(id)).slice(0, 80),
      rects: ['conv-terminal', 'chat-pane', 'companion-head', 'session-stage'].map((id) => { const e = document.querySelector(`[data-testid="${id}"]`); if (!e) return `${id}: 无`; const r = e.getBoundingClientRect(); return `${id}: ${Math.round(r.width)}x${Math.round(r.height)} display=${getComputedStyle(e).display} vis=${getComputedStyle(e).visibility}` }),
    })).catch(() => null)
    console.log(`步骤失败 ${shot.id}.${lang}.${device}：`, JSON.stringify(state))
    console.log(`页面报错 ${shot.id}.${lang}.${device}：`, JSON.stringify(pageErrors.slice(0, 8)))
    throw err
  }
  const withTerminal = Boolean(shot.terminal) && device === 'desktop'
  if (withTerminal) {
    // 条件等待：任一终端的缓冲区出现非空行（不用固定毫秒数）。
    await page.waitForFunction(`(${termLinesInPage})().some((l) => l.trim() !== '')`, null, { timeout: TERM_MS })
    // 缓冲区有字不等于画面已揭开：加载遮罩消失后才截图（否则成品里是「正在打开对话」的转圈）。
    await page.waitForSelector('.term-loading', { state: 'detached', timeout: TERM_MS })
    console.log(`终端诊断 ${shot.id}.${lang}：`, JSON.stringify(await page.evaluate(() => {
      const reg = window.__KITE_MOCK_TERMS__ || {}
      const terms = Object.entries(reg).map(([id, t]) => ({ id, lines: (() => { const b = t.buffer.active; let n = 0; for (let i = 0; i < b.length; i += 1) if ((b.getLine(i)?.translateToString(true) ?? '').trim()) n += 1; return n })(), cols: t.cols, rows: t.rows }))
      const boxes = [...document.querySelectorAll('.xterm, .xterm-screen canvas')].map((e) => { const r = e.getBoundingClientRect(); return `${e.tagName}.${e.className} ${Math.round(r.width)}x${Math.round(r.height)} vis=${e.checkVisibility?.()}` })
      return { terms, boxes }
    })))
  }
  await page.evaluate(() => document.fonts.ready)
  await page.waitForLoadState('networkidle')
  const edition = await page.evaluate(() => window.__KITE_RUNTIME__?.edition)
  if (edition && edition !== 'solo') throw new Error(`${shot.id}.${lang}.${device}：页面版本是 ${edition}，只拍开源版（solo）`)
  const raw = path.join(outDir, 'raw', `${shot.id}.${lang}.${device}.png`)
  await page.screenshot({ path: raw })
  const text = await page.evaluate(pageTextInPage)
  const terminal = withTerminal ? await page.evaluate(termLinesInPage) : null
  await ctx.close()
  return { raw, text, terminal }
}

const dataUrl = async (file) => `data:image/png;base64,${(await readFile(file)).toString('base64')}`

// 合成：底图 + 窗口框 + 原图；输出倍率取 scenes.json 的 scale。
async function compose(browser, shot, lang, files) {
  const [w, h] = cfg.canvas[shot.layout]
  const ctx = await browser.newContext({ viewport: { width: w, height: h }, deviceScaleFactor: cfg.scale })
  await guardRequests(ctx)
  const page = await ctx.newPage()
  await page.goto(pathToFileURL(path.resolve(composeFile)).href)
  const phone = files.phone ? await dataUrl(files.phone) : null
  await page.evaluate(([layout, d, p]) => window.compose(layout, d, p), [shot.layout, await dataUrl(files.desktop), phone])
  const out = path.join(outDir, 'out', `${shot.id}.${lang}.png`)
  await page.screenshot({ path: out, clip: { x: 0, y: 0, width: w, height: h } })
  await ctx.close()
  return out
}

// 关掉 WebGL：容器里没有显卡，终端的 WebGL 画布会截成一片空白；关掉后终端自动回落到 2D 画布，文字照常画出。
const browser = await chromium.launch({ args: ['--no-sandbox', '--disable-dev-shm-usage', '--disable-3d-apis'] })
try {
  for (const shot of shots) {
    for (const lang of Object.keys(cfg.locales)) {
      const desktop = await capture(browser, shot, lang, 'desktop')
      const phone = shot.phone ? await capture(browser, shot, lang, 'phone') : null
      const text = [desktop.text, phone?.text].filter(Boolean).join('\n')
      await writeFile(path.join(outDir, 'text', `${shot.id}.${lang}.json`), JSON.stringify({ page: text, terminal: desktop.terminal }))
      const out = await compose(browser, shot, lang, { desktop: desktop.raw, phone: phone?.raw })
      console.log(`拍好：${shot.id}.${lang} → ${path.basename(out)}`)
    }
  }
} finally {
  await browser.close()
}
console.log(`被拦的外部请求（路径）：${blocked.size ? [...blocked].sort().join(' ') : '无'}`)
