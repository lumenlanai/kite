// 「添加电脑」几何门：真浏览器里量真实 InstallStepsDialog + InstallSteps 的几何（G1–G7，见各断言消息）。
// 页面是同目录的 install-steps.html（真实组件 + 真实样式，进度由页内桩驱动）。
// 用法：pnpm dev --host 127.0.0.1 --port 5761 --strictPort & ，再
//   PLAYWRIGHT_CORE_MODULE=<playwright-core/index.mjs> BASE_URL=http://127.0.0.1:5761 GATE_OUT=<目录> node e2e/install-steps-geometry.mjs
// 量别的页上已经打开的弹框（团队版）：--url <页面地址>，只做不靠状态驱动的 G1、G2、G4、G5，截图留在 GATE_OUT。
// 有断言失败时退出码为 1，失败清单与截图都在 GATE_OUT。
import { mkdir, writeFile } from 'node:fs/promises'
import path from 'node:path'

const { chromium } = await import(process.env.PLAYWRIGHT_CORE_MODULE || 'playwright-core')
const base = (process.env.BASE_URL || 'http://127.0.0.1:5761').replace(/\/+$/, '')
const out = path.resolve(process.env.GATE_OUT || 'install-steps-gate')
const urlArg = process.argv.includes('--url') ? process.argv[process.argv.indexOf('--url') + 1] : ''
await mkdir(out, { recursive: true })
const browser = await chromium.launch({ args: ['--no-sandbox', '--disable-dev-shm-usage', '--disable-3d-apis'] })
const failures = []
let checks = 0
const check = (ok, msg) => (checks++, ok || failures.push(msg))

// 以下两个函数送进页面执行，必须自包含。
const measure = () => {
  const rect = (e) => (e ? ['left', 'top', 'width', 'height'].map((k) => Math.round((e.getBoundingClientRect()[k] + (k === 'left' ? scrollX : k === 'top' ? scrollY : 0)) * 10) / 10) : null)
  const one = (s) => rect(document.querySelector(s))
  const all = (s) => [...document.querySelectorAll(s)].map(rect)
  return { dialog: one('[data-testid="install-dialog"]'), foot: one('[data-testid="install-dialog-foot"]'), status: one('[data-testid="install-status"]'), validity: one('[data-testid="install-validity"]'), titles: all('[data-testid="install-step-title"]'), boxes: all('[data-testid="install-box"]') }
}
const facts = () => {
  const d = document.querySelector('[data-testid="install-dialog"]')
  const box = (b) => ({ ...(b.getBoundingClientRect().toJSON()) })
  const boxes = [...document.querySelectorAll('[data-testid="install-box"]')].map((b) => {
    const cmd = b.querySelector('[data-testid="install-cmd"]')
    const copy = b.querySelector('[data-testid="install-copy"]')
    return { cmdFits: cmd.scrollWidth <= cmd.clientWidth && cmd.scrollHeight <= cmd.clientHeight, box: box(b), copy: box(copy) }
  })
  const scrollers = d ? [...d.querySelectorAll('*')].filter((e) => ['auto', 'scroll'].includes(getComputedStyle(e).overflowY) && e.scrollHeight > e.clientHeight).map((e) => e.getAttribute('data-testid') || e.className) : []
  const st = document.querySelector('[data-testid="install-status"]')
  const text = document.querySelector('[data-testid="install-status-text"]')
  return {
    boxes,
    scrollers,
    dialog: d ? box(d) : null,
    page: { sh: document.documentElement.scrollHeight, sw: document.documentElement.scrollWidth, iw: innerWidth, ih: innerHeight },
    titles: [...document.querySelectorAll('[data-testid="install-step-title"]')].map((e) => e.textContent.trim()),
    trustSteps: document.querySelectorAll('[data-kind="trust"]').length,
    statusFits: !st || (st.scrollHeight <= st.clientHeight && st.scrollWidth <= st.clientWidth && text.scrollHeight <= text.clientHeight),
    statusSize: st ? [st.scrollHeight, st.clientHeight, st.scrollWidth, st.clientWidth, text.scrollHeight, text.clientHeight].join('/') : '',
    statusText: text ? text.textContent.trim() : '',
  }
}
const same = (a, b) => (typeof a === 'number' ? Math.abs(a - b) <= 0.5 : Array.isArray(a) ? Array.isArray(b) && a.length === b.length && a.every((x, i) => same(x, b[i])) : a && typeof a === 'object' ? Object.keys(a).every((k) => same(a[k], b[k])) : a === b)

async function open(page, url) {
  for (let i = 0; i < 3; i++) {
    try {
      await page.goto(url, { waitUntil: 'load' })
      if (!urlArg) await page.waitForFunction(() => window.installHarness?.ready, null, { timeout: 60_000 })
      await page.evaluate(() => document.fonts.ready)
      await page.waitForTimeout(300)
      return
    } catch (e) {
      if (i === 2) throw e
    }
  }
}
const show = (page, scene) => page.evaluate((s) => window.installHarness.show(s), scene)

// G1 G2 G4 G5：当前画面上的静态几何。
function staticChecks(f, tag, { narrow, dialog, trust }) {
  f.boxes.forEach((b, i) => {
    check(b.cmdFits, `${tag} G1 命令框 ${i} 被截断或框内有滚动`)
    check(b.copy.left >= b.box.left - 0.5 && b.copy.right <= b.box.right + 0.5 && b.copy.top >= b.box.top - 0.5 && b.copy.bottom <= b.box.bottom + 0.5 && b.copy.top - b.box.top <= 8, `${tag} G2 复制钮 ${i} 不在命令框右上角内`)
  })
  if (dialog) {
    check(f.dialog.height <= f.page.ih - 32 + 0.5, `${tag} G4 弹框高 ${f.dialog.height} 超过 innerHeight − 32`)
    check(f.page.sh <= f.page.ih && f.page.sw <= f.page.iw, `${tag} G4 页面本身在滚动 ${JSON.stringify(f.page)}`)
    if (narrow) check(Math.abs(f.dialog.left - 16) <= 0.5 && Math.abs(f.page.iw - f.dialog.right - 16) <= 0.5, `${tag} G4 窄屏左右边距不是 16px：${f.dialog.left} / ${f.page.iw - f.dialog.right}`)
    check(f.scrollers.every((s) => s === 'install-dialog-body'), `${tag} G4 弹框里除主体外还有滚动层：${f.scrollers}`)
  }
  if (trust !== undefined) {
    check(f.trustSteps === (trust ? 1 : 0), `${tag} G5 信任步骤数 ${f.trustSteps}`)
    check(trust ? /^1\D/.test(f.titles[0]) && /^2\D/.test(f.titles[1]) : f.titles.length === 1 && !/^\d/.test(f.titles[0]), `${tag} G5 步骤标题编号不对：${f.titles}`)
  }
}

const VIEWPORTS = [{ name: 'desktop', width: 1280, height: 800 }, { name: 'narrow', width: 390, height: 844 }]
const PAIRS = [['G', 'W'], ['W', 'I'], ['I', 'N'], ['N', 'C'], ['I', 'S'], ['O', 'C'], ['W', 'X-expired'], ['W', 'X-replaced'], ['W', 'X-revoked'], ['W', 'X-exhausted'], ['W', 'U'], ['C0', 'O0']]
const LAYOUT_KEYS = ['dialog', 'foot', 'status', 'validity', 'titles', 'boxes']

if (urlArg) {
  for (const vp of VIEWPORTS) {
    const page = await browser.newPage({ viewport: { width: vp.width, height: vp.height } })
    await open(page, urlArg)
    staticChecks(await page.evaluate(facts), `[${vp.name} ${urlArg}]`, { narrow: vp.width < 600, dialog: true })
    await page.screenshot({ path: path.join(out, `url-${vp.name}.png`) })
    await page.close()
  }
} else {
  let shots = 0
  for (const vp of VIEWPORTS) {
    for (const mode of ['dialog', 'embedded']) {
      for (const lang of ['zh', 'en']) {
        for (const trust of [1, 0]) {
          for (const os of ['macos', 'linux', 'windows']) {
            const tag = `[${vp.name} ${mode} ${lang} trust=${trust} ${os}]`
            const page = await browser.newPage({ viewport: { width: vp.width, height: vp.height } })
            await open(page, `${base}/e2e/install-steps.html?${new URLSearchParams({ mode, lang, trust, os })}`)
            const dialog = mode === 'dialog'
            staticChecks(await page.evaluate(facts), tag, { narrow: vp.width < 600, dialog, trust: !!trust })
            // G3：状态切换前后，各区块矩形不变（命令框高度也不变：它按命令全文留高）。
            for (const [from, to] of PAIRS) {
              await show(page, 'W')
              await show(page, from)
              const a = await page.evaluate(measure)
              await show(page, to)
              const b = await page.evaluate(measure)
              LAYOUT_KEYS.filter((k) => !dialog ? !['dialog', 'foot'].includes(k) : true).forEach((k) => check(same(a[k], b[k]), `${tag} G3 ${from}→${to}：${k} 的矩形变了 ${JSON.stringify(a[k])} → ${JSON.stringify(b[k])}`))
            }
            // G7：每种状态下状态条文字不被截断；有机器名时名字自己省略号截断。
            for (const scene of await page.evaluate(() => window.installHarness.scenes)) {
              await show(page, scene)
              const f = await page.evaluate(facts)
              check(f.statusFits, `${tag} G7 状态 ${scene} 的状态条文字被截断（scrollH/clientH/scrollW/clientW/文字scrollH/clientH = ${f.statusSize}）：${f.statusText}`)
            }
            // G6：复制气泡与「怎么排查」浮层浮在上面，出现和消失都不改布局。每种视口 × 形态只在第一组做（要等气泡消失）。
            if (lang === 'zh' && trust === 1 && os === 'windows') {
              await show(page, 'W')
              const a = await page.evaluate(measure)
              await page.click('[data-testid="install-copy"] >> nth=0')
              const bubble = page.locator('[data-testid="install-bubble"]')
              await bubble.waitFor({ timeout: 3000 })
              check(['absolute', 'fixed'].includes(await bubble.evaluate((e) => getComputedStyle(e).position)), `${tag} G6 复制气泡不是浮层`)
              check(same(a, await page.evaluate(measure)), `${tag} G6 复制气泡出现时布局变了`)
              await bubble.waitFor({ state: 'detached', timeout: 4000 })
              check(same(a, await page.evaluate(measure)), `${tag} G6 复制气泡消失后布局变了`)
              await show(page, 'S')
              const c = await page.evaluate(measure)
              // 窄屏内嵌页比视口高：点击前先把链接滚进视野并等滚动停稳，否则点击引发的页面滚动会把刚打开的浮层收掉。
              await page.locator('[data-testid="install-status"] .is-link').scrollIntoViewIfNeeded()
              await page.waitForTimeout(300)
              await page.click('[data-testid="install-status"] .is-link')
              const help = page.locator('[data-testid="install-help"]')
              await help.waitFor({ timeout: 3000 })
              check(['absolute', 'fixed'].includes(await help.evaluate((e) => getComputedStyle(e).position)), `${tag} G6 「怎么排查」不是浮层`)
              check(same(c, await page.evaluate(measure)), `${tag} G6 「怎么排查」出现时布局变了`)
              await page.keyboard.press('Escape')
              await help.waitFor({ state: 'detached', timeout: 3000 })
              check(!dialog || (await page.locator('[data-testid="install-dialog"]').count()) === 1, `${tag} G6 Esc 把弹框一起关了`)
              await show(page, 'C')
              if (shots++ < 4) await page.screenshot({ path: path.join(out, `${vp.name}-${mode}-connected.png`) })
            }
            await page.close()
          }
        }
      }
    }
  }
}
await browser.close()
await writeFile(path.join(out, 'result.json'), JSON.stringify({ checks, failures }, null, 2))
console.log(`几何门：${checks} 条断言，${failures.length} 条失败`)
failures.slice(0, 60).forEach((f) => console.log(`  ✗ ${f}`))
process.exit(failures.length ? 1 : 0)
