// 终端鼠标端到端（C17）：开了鼠标跟踪的 TUI（Claude Code / codex）里，单击、滚轮、拖选送达智能体，
// 观察态下触发接管的那一下只接管、不送达。真 Chrome + 真 TerminalView + 真 xterm 6，喂 mock（pnpm dev）。
// 夹具是同名调试页 e2e/term-mouse.html（也可以人手在里面点）；本脚本通过 window.termMouse 驱动它。
// 矩阵：两家 × {本端掌握、观察态·远端更小、观察态·远端更大} × {单击、滚轮、拖选、悬停}，外加「主视图 + 画中画」。
// 用法：pnpm dev --host 127.0.0.1 --port 5761 --strictPort &，再
//   PLAYWRIGHT_CORE_MODULE=<playwright-core/index.mjs> CHROME_BIN=/usr/bin/google-chrome BASE_URL=http://127.0.0.1:5761 TERM_MOUSE_EVIDENCE=<目录> node e2e/term-mouse.mjs
// 有断言失败时退出码为 1。
import { mkdir, rm, writeFile } from 'node:fs/promises'
import path from 'node:path'
const { chromium } = await import(process.env.PLAYWRIGHT_CORE_MODULE)
const origin = process.env.BASE_URL || 'http://127.0.0.1:5761'
const output = path.resolve(process.env.TERM_MOUSE_EVIDENCE || 'term-mouse-evidence')
await mkdir(path.join(output, 'diagnostics'), { recursive: true })
// 先删旧结果：脚本中途崩了就没有 assertions.json，不能拿上一次的绿当这一次的。
await rm(path.join(output, 'diagnostics', 'assertions.json'), { force: true })
const browser = await chromium.launch({ executablePath: process.env.CHROME_BIN || '/usr/bin/google-chrome', headless: true, args: ['--no-sandbox', '--disable-dev-shm-usage'] })
const failures = []
const results = []
const check = (cond, msg) => { if (!cond) failures.push(msg) }
const sleep = (ms) => new Promise((r) => setTimeout(r, ms))

const GRIDS = { 'observer-smaller': [60, 20], 'observer-larger': [220, 70] }
const AIM = { col: 10, row: 5 }
const cellOf = (g, cols, rows, px, py) => ({
  col: Math.floor((px - g.screen.left) / (g.screen.width / cols)) + 1,
  row: Math.floor((py - g.screen.top) / (g.screen.height / rows)) + 1,
})
const centerOf = (g, cols, rows, c, r) => ({ x: g.screen.left + (c - 0.5) * (g.screen.width / cols), y: g.screen.top + (r - 0.5) * (g.screen.height / rows) })
const atCell = (reports, c) => reports.every((r) => r.x === c.col && r.y === c.row)
const fmt = (reports) => reports.slice(0, 4).map((r) => `${r.x};${r.y}`).join(' ')
const counts = (reports) => ({
  press: reports.filter((r) => !r.up && r.b < 32).length,
  release: reports.filter((r) => r.up).length,
  motion: reports.filter((r) => !r.up && r.b >= 32 && r.b < 64).length,
  wheel: reports.filter((r) => r.b >= 64).length,
})

// 手势在 (x, y) 附近做完，返回途经的像素点（拖选逐点核对格子）。
const GESTURES = {
  click: async (page, p) => { await page.mouse.click(p.x, p.y); return [p] },
  // notches：滚几格。观察态里触发接管的只是第一格；接管之后的几格是新手势，照常送达。
  wheel: async (page, p, notches = 3) => {
    await page.mouse.move(p.x, p.y)
    for (let i = 0; i < notches; i++) { await page.mouse.wheel(0, -120); await sleep(60) }
    return [p]
  },
  drag: async (page, p) => {
    const pts = [p]
    await page.mouse.move(p.x, p.y); await page.mouse.down()
    for (let i = 1; i <= 6; i++) { const q = { x: p.x + i * 40, y: p.y }; await page.mouse.move(q.x, q.y); pts.push(q); await sleep(30) }
    await page.mouse.up()
    return pts
  },
  hover: async (page, p) => {
    const pts = []
    for (let i = 0; i < 6; i++) { const q = { x: p.x + i * 30, y: p.y + 5 }; await page.mouse.move(q.x, q.y); pts.push(q); await sleep(30) }
    return pts
  },
}

const api = (page, fn, arg) => page.evaluate(fn, arg)
const data = (page) => api(page, () => window.termMouse.data())
const geom = (page) => api(page, () => window.termMouse.geom())
const authoritative = (d) => d.resize.filter((r) => !r.transient)

async function open(browserCtx, vendor, scene) {
  const page = await browserCtx.newPage()
  page.on('pageerror', (e) => failures.push(`${vendor}/${scene} pageerror: ${e.message}`))
  page.on('dialog', async (d) => { failures.push(`${vendor}/${scene}: 出现了原生对话框 ${d.type()}`); await d.dismiss() })
  await page.goto(`${origin}/e2e/term-mouse.html?vendor=${vendor}`)
  await page.waitForFunction(() => window.termMouse?.ready, null, { timeout: 90000 })
  await api(page, (s) => window.termMouse.scene(s), scene)
  await sleep(500)
  return page
}

try {
  for (const vendor of ['claude-code', 'codex']) {
    const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 }, timezoneId: 'Asia/Shanghai' })
    // 本端掌握尺寸：鼠标上报齐全
    for (const gesture of ['click', 'wheel', 'drag', 'hover']) {
      const tag = `${vendor}/owner/${gesture}`
      const page = await open(ctx, vendor, 'owner')
      const g = await geom(page)
      check(g.mouseEvents, `${tag}: 终端没有进入鼠标跟踪`)
      check(!g.followHint, `${tag}: 本端掌握尺寸时不该有跟随角标`)
      await api(page, () => window.termMouse.reset())
      await GESTURES[gesture](page, { x: g.screen.left + 100, y: g.screen.top + 60 })
      await sleep(300)
      const d = await data(page)
      const c = counts(d.mouse)
      if (gesture === 'click') { check(c.press === 1 && c.release === 1, `${tag}: 按下 / 松开应各 1 条，实际 ${JSON.stringify(c)}`) }
      if (gesture === 'wheel') check(c.wheel === 3, `${tag}: 滚轮应 3 条，实际 ${c.wheel}`)
      if (gesture === 'drag') check(c.press === 1 && c.release === 1 && c.motion >= 1, `${tag}: 拖选应有 1 按下 + 1 松开 + 移动，实际 ${JSON.stringify(c)}`)
      if (gesture === 'hover') check(c.motion >= 1 && c.press === 0, `${tag}: 悬停应只有移动上报，实际 ${JSON.stringify(c)}`)
      check(authoritative(d).length === 0, `${tag}: 本端掌握尺寸时不该再上报尺寸`)
      results.push({ vendor, scene: 'owner', gesture, ...c, resizes: authoritative(d).length })
      await page.close()
    }

    // 观察态：远端更小（不缩放）/ 更大（CSS 缩小）
    for (const scene of ['observer-smaller', 'observer-larger']) {
      const [rc, rr] = GRIDS[scene]
      for (const gesture of ['click', 'wheel', 'drag', 'hover']) {
        const tag = `${vendor}/${scene}/${gesture}`
        const page = await open(ctx, vendor, scene)
        const before = await geom(page)
        check(before.followHint && before.claimBtn, `${tag}: 前提不成立，应处于观察态（有跟随角标与接管按钮）`)
        if (scene === 'observer-larger') check(before.stageTransform && before.stageTransform !== 'none', `${tag}: 远端更大时终端应被缩小`)
        const aim = centerOf(before, rc, rr, AIM.col, AIM.row)
        await api(page, () => window.termMouse.reset())
        const pts = await GESTURES[gesture](page, aim, 1)
        await sleep(500)
        const d = await data(page)
        const after = await geom(page)
        if (gesture === 'hover') {
          // 悬停不是操作意图：丢弃，且不接管。
          check(d.mouse.length === 0, `${tag}: 观察态悬停应 0 帧，实际 ${d.mouse.length}`)
          check(after.claimBtn && authoritative(d).length === 0, `${tag}: 悬停不应触发接管`)
          results.push({ vendor, scene, gesture, frames: d.mouse.length, claimed: !after.claimBtn })
          await page.close()
          continue
        }
        // 接管那一下：只接管、不送达
        check(d.mouse.length === 0, `${tag}: 接管那一下应 0 帧鼠标上报，实际 ${d.mouse.length} 条（${fmt(d.mouse)}），瞄准 ${AIM.col};${AIM.row}`)
        if (d.mouse.length) check(atCell(d.mouse, { col: AIM.col, row: AIM.row }), `${tag}: 接管那一下送出的上报坐标 ${fmt(d.mouse)} 与瞄准的 ${AIM.col};${AIM.row} 不是同一格`)
        check(!after.claimBtn && !after.followHint, `${tag}: 接管后跟随角标应消失`)
        const rs = authoritative(d)
        check(rs.length === 1, `${tag}: 接管应恰好上报 1 次尺寸，实际 ${rs.length}`)
        check(after.stageTransform === 'none' || after.stageTransform === null, `${tag}: 接管后不应再缩放，实际 ${after.stageTransform}`)
        if (gesture === 'click' && scene === 'observer-larger') await page.screenshot({ path: path.join(output, `${vendor}-${scene}-after.png`) })
        const first = { frames: d.mouse.length, resize: rs[0] ? [rs[0].cols, rs[0].rows] : null }

        // 紧接着做同一个手势：送达，且按 resize 回执里的行列与屏上像素算出的格子逐格相等。
        if (rs[0]) {
          await sleep(500)
          const g2 = await geom(page)
          const { cols, rows } = rs[0]
          const aim2 = centerOf(g2, cols, rows, AIM.col, AIM.row)
          await api(page, () => window.termMouse.reset())
          const pts2 = await GESTURES[gesture](page, aim2)
          await sleep(400)
          const d2 = await data(page)
          const c2 = counts(d2.mouse)
          const cells = pts2.map((q) => cellOf(g2, cols, rows, q.x, q.y))
          const want = new Set(cells.map((c) => `${c.col};${c.row}`))
          const stray = d2.mouse.filter((r) => !want.has(`${r.x};${r.y}`))
          check(stray.length === 0, `${tag}: 接管之后的手势有上报落在没点过的格子上 ${fmt(stray)}（回执 ${cols}×${rows}，应在 ${[...want].join(' ')}）`)
          if (gesture === 'click') check(c2.press === 1 && c2.release === 1, `${tag}: 接管后单击应送达按下 / 松开各 1，实际 ${JSON.stringify(c2)}`)
          if (gesture === 'click') check(atCell(d2.mouse, cells[0]), `${tag}: 接管后单击坐标 ${fmt(d2.mouse)} 应逐格等于 ${cells[0].col};${cells[0].row}`)
          if (gesture === 'wheel') check(c2.wheel === 3, `${tag}: 接管后滚轮应送达 3 条，实际 ${c2.wheel}`)
          if (gesture === 'drag') {
            const press = d2.mouse.find((r) => !r.up && r.b < 32)
            const release = d2.mouse.find((r) => r.up)
            check(c2.press === 1 && c2.release === 1, `${tag}: 接管后拖选应送达按下 / 松开各 1，实际 ${JSON.stringify(c2)}`)
            check(press && press.x === cells[0].col && press.y === cells[0].row, `${tag}: 拖选起点 ${press ? `${press.x};${press.y}` : '无'} 应逐格等于 ${cells[0].col};${cells[0].row}`)
            const last = cells[cells.length - 1]
            check(release && release.x === last.col && release.y === last.row, `${tag}: 拖选终点 ${release ? `${release.x};${release.y}` : '无'} 应逐格等于 ${last.col};${last.row}`)
          }
          results.push({ vendor, scene, gesture, first, then: { ...c2, first: d2.mouse[0] ? `${d2.mouse[0].x};${d2.mouse[0].y}` : null, want: [...want] } })
        } else results.push({ vendor, scene, gesture, first })
        await page.close()
      }
    }

    // 多终端：主视图 + 画中画
    {
      const tag = `${vendor}/multi`
      const page = await open(ctx, vendor, 'multi')
      const g = await geom(page)
      check(g.pipCount === 1 && g.pipSwap, `${tag}: 画中画没渲染出来（${g.pipCount} 个）`)
      if (g.pipSwap) {
        const px = g.pipSwap.left + g.pipSwap.width / 2
        const py = g.pipSwap.top + g.pipSwap.height / 2
        await api(page, () => window.termMouse.reset())
        // 画中画上：移动 + 滚轮（不点，点一下是「与主屏互换」）
        await GESTURES.hover(page, { x: px - 60, y: py - 10 })
        await GESTURES.wheel(page, { x: px, y: py })
        await sleep(400)
        const d = await data(page)
        const g2 = await geom(page)
        check(d.mouse.length === 0, `${tag}: 鼠标在画中画上应 0 帧，实际 ${d.mouse.length}（${fmt(d.mouse)}）`)
        check(authoritative(d).length === 0, `${tag}: 鼠标在画中画上不应认领 / 上报尺寸`)
        check(!!g2.mouseEvents && !g2.followHint, `${tag}: 主视图状态不该被画中画上的鼠标改变`)
        results.push({ vendor, scene: 'multi-pip', frames: d.mouse.length, resizes: authoritative(d).length })
        // 主视图照常
        const base = await geom(page)
        await api(page, () => window.termMouse.reset())
        await GESTURES.click(page, { x: base.screen.left + 100, y: base.screen.top + 60 })
        await GESTURES.wheel(page, { x: base.screen.left + 100, y: base.screen.top + 60 })
        await sleep(300)
        const dm = await data(page)
        const cm = counts(dm.mouse)
        check(cm.press === 1 && cm.release === 1 && cm.wheel === 3, `${tag}: 主视图应照常送达，实际 ${JSON.stringify(cm)}`)
        check(dm.mouse.every((r) => r.sid === dm.sid), `${tag}: 主视图的上报应都属于主会话`)
        results.push({ vendor, scene: 'multi-main', ...cm })
      }
      await page.close()
    }
    await ctx.close()
  }
} finally {
  await writeFile(path.join(output, 'diagnostics', 'results.json'), JSON.stringify(results, null, 1))
  await writeFile(path.join(output, 'diagnostics', 'assertions.json'), JSON.stringify({ failures, cases: results.length }, null, 1))
  await browser.close()
}
for (const r of results) console.log(JSON.stringify(r))
console.log(failures.length ? `=== TERM-MOUSE-FAIL ${failures.length}\n${failures.join('\n')}` : `=== TERM-MOUSE-PASS ${results.length}`)
process.exit(failures.length ? 1 : 0)
