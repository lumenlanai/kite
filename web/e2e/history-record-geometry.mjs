// 已结束行动「对话」页的几何门：成员浮层打开 / 收起前后，胶囊行与对话区的位置、尺寸一个像素都不变（提示一律不占位）。
// 页面是 dev server 的 mock 数据：演示行动 t_hw 有 17 个对话（主持 1 + 成员 16，含已收起的），多于 8 个，走成员浮层。
// 用法：pnpm dev --host 127.0.0.1 --port 5763 --strictPort & ，再
//   PLAYWRIGHT_CORE_MODULE=<playwright-core/index.mjs> BASE_URL=http://127.0.0.1:5763 GATE_OUT=<目录> node e2e/history-record-geometry.mjs
// 有断言失败时退出码为 1，失败清单与截图都在 GATE_OUT。
import { mkdir, writeFile } from 'node:fs/promises'
import path from 'node:path'

const { chromium } = await import(process.env.PLAYWRIGHT_CORE_MODULE || 'playwright-core')
const base = (process.env.BASE_URL || 'http://127.0.0.1:5763').replace(/\/+$/, '')
const out = path.resolve(process.env.GATE_OUT || 'history-record-gate')
await mkdir(out, { recursive: true })
const failures = []
let checks = 0
let stage = '启动'
const check = (ok, msg) => (checks++, ok || failures.push(msg))
const at = (s) => { stage = s; console.log(`· ${s}`) }
const finish = async (timeout) => {
  failures.slice(0, 40).forEach((f) => console.log(`  ✗ ${f}`))
  console.log(`共 ${checks} 条断言，${failures.length} 条失败${timeout ? `；超时，停在「${stage}」` : ''}`)
  await writeFile(path.join(out, 'result.json'), JSON.stringify({ checks, failures, timeout: timeout ? stage : undefined }, null, 2)).catch(() => undefined)
  process.exit(failures.length || timeout ? 1 : 0)
}
setTimeout(() => void finish(true), 5 * 60_000)

const browser = await chromium.launch({ args: ['--no-sandbox', '--disable-dev-shm-usage', '--disable-3d-apis'] })
const page = await browser.newPage({ viewport: { width: 1366, height: 860 }, locale: 'zh-CN' })
const settle = () => page.evaluate(async () => {
  await document.fonts.ready
  const finite = document.getAnimations().filter((a) => a.effect && a.effect.getComputedTiming().iterations !== Infinity)
  await Promise.race([Promise.all(finite.map((a) => a.finished.catch(() => undefined))), new Promise((r) => setTimeout(r, 3000))])
  await new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r)))
})
// 胶囊行、对话区、整页的几何（含页面滚动位置）。
const layout = () => page.evaluate(() => {
  const box = (sel) => { const e = document.querySelector(sel); if (!e) return null; const r = e.getBoundingClientRect(); return { l: r.left + scrollX, t: r.top + scrollY, w: r.width, h: r.height } }
  return { chips: box('[data-testid="history-record-chips"]'), pane: box('.hrv-pane'), root: box('[data-testid="history-record"]'), scroll: [scrollX, scrollY], chipCount: document.querySelector('[data-testid="history-record-chips"]')?.children.length ?? -1 }
})
const same = (a, b) => !!a && !!b && ['l', 't', 'w', 'h'].every((k) => Math.abs(a[k] - b[k]) <= 0.5)
const sameLayout = (a, b, what) => {
  check(same(a.chips, b.chips), `${what}：胶囊行位置或尺寸变了 ${JSON.stringify(a.chips)} → ${JSON.stringify(b.chips)}`)
  check(same(a.pane, b.pane), `${what}：对话区位置或尺寸变了 ${JSON.stringify(a.pane)} → ${JSON.stringify(b.pane)}`)
  check(same(a.root, b.root), `${what}：对话页整体尺寸变了`)
  check(a.scroll.join() === b.scroll.join(), `${what}：页面滚动位置变了`)
  check(a.chipCount === b.chipCount, `${what}：胶囊行子节点数变了 ${a.chipCount} → ${b.chipCount}`)
}
const picker = '[data-testid="history-talk-picker"]'
const openPicker = async () => {
  await page.click('[data-testid="history-record-talks"]')
  await page.waitForSelector(picker, { state: 'visible', timeout: 10_000 })
  await settle()
}
const closePicker = async () => {
  await page.keyboard.press('Escape')
  await page.waitForSelector(picker, { state: 'detached', timeout: 10_000 })
  await settle()
}

try {
  at('打开已结束行动的对话页')
  await page.goto(`${base}/actions?mock=1&task=task:t_hw`, { waitUntil: 'load' })
  await page.waitForSelector('[data-testid="history-record-talks"]', { timeout: 60_000 })
  await settle()
  const closed = await layout()
  check(!!closed.chips && !!closed.pane, '对话页没有胶囊行或对话区')
  check((await page.textContent('[data-testid="history-record-talks"]'))?.includes('成员 · 16'), '按钮应写「成员 · 16」')
  await page.screenshot({ path: path.join(out, 'closed.png') })

  at('打开成员浮层')
  await openPicker()
  const info = await page.evaluate((sel) => {
    const p = document.querySelector(sel)
    const b = document.querySelector('[data-testid="history-record-talks"]').getBoundingClientRect()
    const r = p.getBoundingClientRect()
    return { inBody: p.parentElement === document.body, fixed: getComputedStyle(p).position === 'fixed', belowBtn: r.top >= b.bottom - 1, items: p.querySelectorAll('[data-testid="history-talk-item"]').length }
  }, picker)
  check(info.inBody, '浮层应挂在 body 下，不进胶囊行与对话区之间')
  check(info.fixed, '浮层应是浮动定位')
  check(info.belowBtn, '浮层应贴在按钮下方')
  check(info.items > 0 && info.items <= 40, `浮层首批应渲染 1–40 条，实际 ${info.items}`)
  sameLayout(closed, await layout(), '浮层打开后')
  await page.screenshot({ path: path.join(out, 'open.png') })

  at('筛选无结果')
  await page.fill('[data-testid="history-talk-filter"]', '不存在的名称')
  await settle()
  check(await page.isVisible('[data-testid="history-talk-nomatch"]'), '筛选无结果时应出现「没有匹配的对话。」')
  sameLayout(closed, await layout(), '筛选无结果时')

  at('收起浮层')
  await closePicker()
  sameLayout(closed, await layout(), '浮层收起后')

  at('完整输出读取失败时的布局')
  await page.waitForSelector('[data-testid="chat-rows"] [data-row-key]', { timeout: 10_000 })
  const blobId = 'a'.repeat(64)
  const sessionId = await page.evaluate(async (id) => {
    const { useConvStore } = await import('/src/stores/conv.ts')
    const conv = useConvStore()
    const key = Object.keys(conv.entries).find((k) => k.startsWith('rec:') && conv.entries[k].watchers && conv.entries[k].record)
    if (!key) throw new Error('未找到当前记录')
    const sessionId = key.slice(4)
    const e = conv.entries[key]
    const seq = e.lastSeq + 1
    conv.onSnapshot({
      sessionId, epoch: e.epoch, rev: e.rev + 1, lastSeq: seq, support: e.support, record: e.record,
      compacting: null, items: [...e.items, {
        id: 'geometry-shell', kind: 'user', seq, text: '! echo geometry',
        shell: { command: 'echo geometry', state: 'done', stdout: 'geometry', ref: { id, bytes: 8192 } },
      }],
    })
    return sessionId
  }, blobId)
  const bodyPath = `/sessions/${encodeURIComponent(sessionId)}/conv-blobs/${blobId}`
  let releaseFailure
  let laterPages = 0
  const failure = new Promise((resolve) => { releaseFailure = resolve })
  // 首页取到、后面的页一直 503：提示只弹一次，按退避重取，不对同一偏移连发。
  await page.route((url) => url.pathname.endsWith(bodyPath), async (route) => {
    if (new URL(route.request().url()).searchParams.get('offset') === '0') {
      await route.fulfill({ status: 200, json: { content: 'geometry\n', nextOffset: 9 } })
      return
    }
    laterPages++
    await failure
    await route.fulfill({ status: 503, json: { error: 'retry' } })
  })
  const sent = page.waitForRequest((r) => r.method() === 'GET' && new URL(r.url()).pathname.endsWith(bodyPath) && new URL(r.url()).searchParams.get('offset') !== '0', { timeout: 10_000 })
  await page.getByTestId('chat-shell-body').click()
  check(!!(await sent), '完整输出读取请求应已经发出')
  const selector = '[data-testid="chat-rows"] [data-row-key], [data-testid="chat-shell"]'
  const before = await page.evaluate((sel) => {
    window.geometryNodes = Array.from(document.querySelectorAll(sel))
    const boxes = window.geometryNodes.map((node) => {
      const { left: l, top: t, width: w, height: h } = node.getBoundingClientRect()
      return { l, t, w, h }
    })
    return { boxes, rows: window.geometryNodes.some((node) => node.hasAttribute('data-row-key')),
      cards: window.geometryNodes.some((node) => node.matches('[data-testid="chat-shell"]')) }
  }, selector)
  check(before.rows && before.cards, '测量前应有可见行与输出卡片')
  releaseFailure()
  const toast = page.getByTestId('toast').filter({ hasText: '没能取到完整输出' })
  await toast.waitFor({ state: 'visible', timeout: 10_000 })
  check(await toast.isVisible(), '失败提示应出现在顶部浮层')
  const after = await page.evaluate((sel) => {
    const nodes = Array.from(document.querySelectorAll(sel))
    return { sameNodes: nodes.length === window.geometryNodes.length && nodes.every((node, i) => node === window.geometryNodes[i]),
      boxes: nodes.map((node) => {
        const { left: l, top: t, width: w, height: h } = node.getBoundingClientRect()
        return { l, t, w, h }
      }) }
  }, selector)
  check(after.sameNodes && after.boxes.length > 0, '提示前后应测到同一批行和卡片节点')
  before.boxes.forEach((box, i) => check(same(box, after.boxes[i]), `读取失败改变了第 ${i + 1} 个节点的布局`))
  await page.waitForTimeout(3500)
  check(laterPages <= 3, `后面的页持续 503 时 3.5 秒内请求了 ${laterPages} 次，应按退避不超过 3 次`)
} catch (e) {
  failures.push(`门没跑完（停在「${stage}」）：${e instanceof Error ? e.message : String(e)}`)
  await page.screenshot({ path: path.join(out, 'error.png') }).catch(() => undefined)
}
await browser.close()
await finish(false)
