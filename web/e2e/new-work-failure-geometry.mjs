// 新建对话「起会话失败用浮层、不占位」几何门：真浏览器里在新建输入框点发送，让这次起会话被拒，
// 失败原因只出现在右上角的浮层里；弹出前、弹出时、浮层消失后，输入框、标签行里每个元素与发送按钮的位置与高度都不变，
// 输入框下方也没有多出任何节点。在 dev 夹具页（e2e/new-work.html）上运行：BASE_URL、PLAYWRIGHT_CORE_MODULE、GATE_OUT（输出目录）。
// 另量就绪检查：「正在检查」→「响应慢」→ 结果，三种状态之间就绪面板与输入框、标签行、发送按钮都不动。
// 有断言失败时退出码为 1，失败清单与截图都在 GATE_OUT。
import { mkdir, writeFile } from 'node:fs/promises'
import path from 'node:path'

const origin = process.env.BASE_URL || 'http://127.0.0.1:5761'
const out = path.resolve(process.env.GATE_OUT || 'new-work-failure-gate')
await mkdir(out, { recursive: true })
const { chromium } = await import(process.env.PLAYWRIGHT_CORE_MODULE || 'playwright-core')
const browser = await chromium.launch({ args: ['--no-sandbox', '--disable-dev-shm-usage', '--disable-3d-apis'] })
const failures = []
const check = (ok, msg) => { if (!ok) failures.push(msg) }

// 以下函数送进页面执行，必须自包含。量：输入框、标签行里的每个直接子元素、发送按钮（整块位置与大小），以及输入框所在容器的子节点数。
const measure = () => {
  const rect = (e) => { if (!e) return null; const b = e.getBoundingClientRect(); return { l: +b.left.toFixed(1), t: +(b.top + scrollY).toFixed(1), w: +b.width.toFixed(1), h: +b.height.toFixed(1) } }
  const input = document.querySelector('[data-testid="nwc-input"]')
  const row = document.querySelector('.nwc-row')
  return {
    input: rect(input),
    row: rect(row),
    rowKids: row ? [...row.children].map(rect) : [],
    send: rect(document.querySelector('[data-testid="nwc-send"]')),
    siblings: row?.parentElement ? row.parentElement.children.length : 0,
    status: !!document.querySelector('[data-testid="nwc-status"]'),
    panel: rect(document.querySelector('[data-testid="nwc-readiness"]')),
  }
}

for (const viewport of [{ width: 1280, height: 800 }, { width: 760, height: 800 }]) {
  const label = `${viewport.width}x${viewport.height}`
  const page = await browser.newPage({ viewport, locale: 'zh-CN' })
  try {
    await page.goto(`${origin}/e2e/new-work.html?c=composer&initMachine=PC-A&initAgent=claude&lang=zh`)
    const input = page.getByTestId('nwc-input')
    await input.waitFor({ timeout: 30000 })
    await page.evaluate(() => document.fonts.ready)
    // 让下一次起会话被拒：页内把 startSession 换成「直接回一条被拒回执」（原因码是新开对话会遇到的审批方式被拒）。
    await page.evaluate(async () => {
      const { kite } = await import('/src/api/ws.ts')
      kite.startSession = (machineId, _agent, _workspace, _model, _prompt, _permission, _transport, requestId) => {
        setTimeout(() => { for (const listener of kite.sessionStartListeners) listener({ requestId, machineId, code: 'permission_mode_unsupported', message: 'x' }) }, 50)
        return undefined
      }
    })
    await input.fill('帮我看看这个仓库')
    await page.getByTestId('nwc-send').waitFor({ timeout: 30000 })
    await page.waitForFunction(() => document.querySelector('[data-testid="nwc-send"]')?.getAttribute('aria-busy') === 'false', null, { timeout: 30000 })
    const before = await page.evaluate(measure)
    await page.screenshot({ path: path.join(out, `${label}-before.png`) })
    await page.getByTestId('nwc-send').click()
    const toast = page.getByTestId('toast').filter({ hasText: '这个智能体用不了所选的审批方式' })
    await toast.waitFor({ timeout: 10000 })
    await page.waitForTimeout(400)
    const during = await page.evaluate(measure)
    await page.screenshot({ path: path.join(out, `${label}-during.png`) })
    // 失败后再点发送即重试：浮层不挡路；这里直接等浮层自己消失（9 秒）后再量。
    await toast.waitFor({ state: 'detached', timeout: 15000 })
    await page.waitForTimeout(300)
    const after = await page.evaluate(measure)
    await page.screenshot({ path: path.join(out, `${label}-after.png`) })
    for (const [tag, m] of [['弹出时', during], ['消失后', after]]) {
      check(JSON.stringify(m.input) === JSON.stringify(before.input), `${label} ${tag}: 输入框位置或大小变了 ${JSON.stringify([before.input, m.input])}`)
      check(JSON.stringify(m.rowKids) === JSON.stringify(before.rowKids), `${label} ${tag}: 标签行里元素的位置或大小变了 ${JSON.stringify([before.rowKids, m.rowKids])}`)
      check(JSON.stringify(m.send) === JSON.stringify(before.send), `${label} ${tag}: 发送按钮位置或大小变了 ${JSON.stringify([before.send, m.send])}`)
      check(m.siblings === before.siblings, `${label} ${tag}: 输入区下方多出了节点 ${before.siblings} → ${m.siblings}`)
      check(m.status === before.status, `${label} ${tag}: 输入框下方的状态行出现或消失了`)
    }
  } catch (error) {
    failures.push(`${label}: ${error.message}`)
  } finally {
    await page.close()
  }
}
for (const [width, height, lang, scene, state] of [[1280, 800, 'zh', 'ready', 'ready'], [1280, 800, 'zh', 'low_balance', 'blocked'], [390, 844, 'zh', 'ready', 'ready'], [390, 844, 'en', 'ready', 'ready']]) {
  const label = `readiness-${width}-${lang}-${scene}`
  const page = await browser.newPage({ viewport: { width, height } })
  try {
    await page.goto(`${origin}/e2e/new-work.html?c=composer&initMachine=PC-A&initAgent=deepseek&lang=${lang}&dsr=${scene}&dsrWait=1`)
    const panel = (s) => page.locator(`[data-testid="nwc-readiness"][data-state="${s}"]`)
    await panel('checking').waitFor({ timeout: 30000 })
    await page.evaluate(() => document.fonts.ready)
    const seen = [await page.evaluate(measure)]
    await panel('slow').waitFor({ timeout: 10000 })
    seen.push(await page.evaluate(measure))
    await page.screenshot({ path: path.join(out, `${label}-slow.png`) })
    await page.evaluate(() => window.dispatchEvent(new Event('kite:mock-readiness')))
    await panel(state).waitFor({ state: 'attached', timeout: 10000 })
    seen.push(await page.evaluate(measure))
    for (const part of ['panel', 'input', 'send']) {
      const [a, b, c] = seen.map((m) => JSON.stringify(m[part]))
      check(a !== 'null' && a === b && b === c, `${label}: ${part} 在三种状态之间变了 ${[a, b, c].join(' → ')}`)
    }
  } catch (error) {
    failures.push(`${label}: ${error.message}`)
  } finally {
    await page.close()
  }
}
await browser.close()
await writeFile(path.join(out, 'assertions.json'), `${JSON.stringify({ passed: failures.length === 0, failures }, null, 2)}\n`)
console.log(JSON.stringify({ passed: failures.length === 0, failures }, null, 2))
if (failures.length) process.exitCode = 1
