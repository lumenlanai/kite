// UI-F 全站替换视觉门：dev mock 下遍历各页，凡带弹出属性的按钮（aria-haspopup）与统一下拉（.ksel）逐个点开，
// 断言浮层在视口内、真点得到（顶层命中的就是浮层本身）、Esc 能收，并留截图。
// 用法：BASE_URL=http://127.0.0.1:5392 OUT=<证据目录> PLAYWRIGHT_CORE_MODULE=… CHROME_BIN=… node e2e/replace-all.mjs
import { createRequire } from 'node:module'
import { mkdir, writeFile } from 'node:fs/promises'
import path from 'node:path'

const require = createRequire(import.meta.url)
const { chromium } = require(process.env.PLAYWRIGHT_CORE_MODULE)
const base = process.env.BASE_URL || 'http://127.0.0.1:5392'
const out = process.env.OUT
const routes = (process.env.ROUTES || '/actions,/devices,/mail,/debug,/keys,/knowledge,/trust,/release,/projects').split(',')
const widths = (process.env.WIDTHS || '1568,390').split(',').map(Number)
await mkdir(path.join(out, 'after'), { recursive: true })
await mkdir(path.join(out, 'diagnostics'), { recursive: true })

const failures = []
const log = []
const browser = await chromium.launch({ executablePath: process.env.CHROME_BIN, args: ['--no-sandbox'] })
try {
  for (const lang of ['zh', 'en']) for (const theme of ['light', 'dark']) for (const w of widths) {
    const h = w > 600 ? 900 : 844
    const ctx = await browser.newContext({ viewport: { width: w, height: h }, locale: lang === 'zh' ? 'zh-CN' : 'en-US' })
    const page = await ctx.newPage()
    await page.addInitScript(([m, l]) => { localStorage.setItem('kite.lang', l); localStorage.setItem('kite.theme', m) }, [theme, lang])
    const errs = []
    page.on('pageerror', (e) => { if (!/dynamically imported module/.test(e.message)) errs.push(e.message) })
    for (const route of routes) {
      const tag = `${lang}-${theme}-${w}${route.replace(/\//g, '_')}`
      await page.goto(`${base}${route}?mock=1`, { waitUntil: 'networkidle' }).catch(() => {})
      await page.waitForTimeout(400)
      const overflow = await page.evaluate(() => document.documentElement.scrollWidth > innerWidth + 1)
      if (overflow) failures.push(`${tag}: 页面横向溢出`)
      const n = await page.evaluate(() => document.querySelectorAll('button[aria-haspopup], .ksel').length)
      let opened = 0
      for (let i = 0; i < Math.min(n, 12); i++) {
        const btn = page.locator('button[aria-haspopup], .ksel').nth(i)
        if (!(await btn.isVisible().catch(() => false))) continue
        const popup = await btn.getAttribute('aria-haspopup')
        const label = ((await btn.getAttribute('data-testid')) || (await btn.innerText().catch(() => '')) || `#${i}`).trim().slice(0, 30)
        try { await btn.click({ timeout: 2000 }) } catch (e) { failures.push(`${tag}/${label}: 点不到按钮 ${String(e.message).split('\n').filter((x) => /intercept/.test(x)).slice(0, 2).join(' / ')}`); continue }
        await page.waitForTimeout(320)
        const info = await page.evaluate(() => {
          const el = [...document.querySelectorAll('.ap')].pop()
          if (!el) return null
          const r = el.getBoundingClientRect()
          const hit = document.elementFromPoint(r.left + Math.min(r.width / 2, 40), r.top + Math.min(r.height / 2, 14))
          return { l: r.left, t: r.top, r: r.right, b: r.bottom, vw: innerWidth, vh: innerHeight, hit: !!hit && el.contains(hit), n: document.querySelectorAll('.ap').length }
        })
        if (!info) {
          // 点开的是一个模态弹框：弹框里的每个统一下拉也逐个点开（浮层要挂进弹框、真点得到），再关掉弹框。
          const dlg = page.locator('dialog[open]').last()
          if (await dlg.count()) {
            const dn = await dlg.locator('.ksel-btn').count()
            log.push(`${tag}/${label}: 弹框，内含统一下拉 ${dn} 个`)
            for (let k = 0; k < Math.min(dn, 8); k++) {
              const kb = dlg.locator('.ksel-btn').nth(k)
              if (!(await kb.isVisible().catch(() => false)) || (await kb.isDisabled().catch(() => false))) continue
              try { await kb.click({ timeout: 2000 }) } catch (e) { failures.push(`${tag}/${label}/弹框下拉#${k}: 点不到 ${String(e.message).split('\n').filter((x) => /intercept/.test(x)).slice(0, 1).join('')}`); continue }
              await page.waitForTimeout(300)
              const di = await page.evaluate(() => {
                const el = [...document.querySelectorAll('.ap')].pop()
                if (!el) return null
                const r = el.getBoundingClientRect()
                const hit = document.elementFromPoint(r.left + Math.min(r.width / 2, 40), r.top + Math.min(r.height / 2, 14))
                return { inDialog: !!el.closest('dialog[open]'), hit: !!hit && el.contains(hit), l: r.left, t: r.top, r: r.right, b: r.bottom, vw: innerWidth, vh: innerHeight }
              })
              if (!di) failures.push(`${tag}/${label}/弹框下拉#${k}: 点开后没有浮层`)
              else {
                if (!di.inDialog) failures.push(`${tag}/${label}/弹框下拉#${k}: 浮层没挂进弹框`)
                if (!di.hit) failures.push(`${tag}/${label}/弹框下拉#${k}: 浮层被盖住`)
                if (di.l < -1 || di.t < -1 || di.r > di.vw + 1 || di.b > di.vh + 1) failures.push(`${tag}/${label}/弹框下拉#${k}: 浮层越出视口`)
                if (k === 0) await page.screenshot({ path: path.join(out, 'after', `${tag}-dialog-${i}.png`) })
                opened++
              }
              await page.keyboard.press('Escape')
              await page.waitForTimeout(120)
            }
            await page.keyboard.press('Escape')
            await page.waitForTimeout(200)
            if (await page.locator('dialog[open]').count()) await page.locator('dialog[open] button').first().click({ timeout: 1500 }).catch(() => {})
          } else log.push(`${tag}/${label}: 点开后无浮层（可能是页内按钮）`)
          // 点开的若是页内的编辑层等，整页重来，免得挡住后面的按钮
          await page.goto(`${base}${route}?mock=1`, { waitUntil: 'networkidle' }).catch(() => {})
          await page.waitForTimeout(300)
          continue
        }
        opened++
        if (info.l < -1 || info.t < -1 || info.r > info.vw + 1 || info.b > info.vh + 1) failures.push(`${tag}/${label}: 浮层越出视口 ${JSON.stringify(info)}`)
        if (!info.hit) failures.push(`${tag}/${label}: 浮层被别的元素盖住`)
        if (i < 3) await page.screenshot({ path: path.join(out, 'after', `${tag}-${i}.png`) })
        await page.keyboard.press('Escape')
        await page.waitForTimeout(120)
        if (await page.locator('.ap').count()) failures.push(`${tag}/${label}: Esc 没收起`)
      }
      log.push(`${tag}: 可点开 ${opened}/${n}`)
    }
    // —— 设备页电脑菜单里的两个弹框（机器设置、分享给…）：弹框里的统一下拉逐个点开
    for (const [name, idx] of [['settings', 1], ['share', 7]]) {
      const tag = `${lang}-${theme}-${w}_devices-${name}`
      await page.goto(`${base}/devices?mock=1`, { waitUntil: 'networkidle' }).catch(() => {})
      await page.waitForTimeout(400)
      try {
        // 窄屏：详情栏是抽屉，先点一台电脑把它拉出来
        if (w <= 600) { await page.locator('[data-testid=dev-pc]').first().click({ timeout: 3000 }); await page.waitForTimeout(400) }
        await page.locator('[data-testid=dev-menu-btn]').first().click({ timeout: 3000 })
        await page.waitForTimeout(300)
        await page.locator('.ap .ctx-item').nth(idx).click({ timeout: 3000 })
        await page.waitForTimeout(500)
      } catch (e) { failures.push(`${tag}: 打不开弹框 ${String(e.message).split('\n').filter((x) => /intercept|waiting for|resolved/.test(x)).slice(0, 3).join(' / ')}`); continue }
      const kn = await page.locator('.ksel-btn:visible').count()
      log.push(`${tag}: 弹框里统一下拉 ${kn} 个`)
      if (!kn && name === 'share') failures.push(`${tag}: 弹框里没找到统一下拉`)
      for (let k = 0; k < Math.min(kn, 6); k++) {
        const kb = page.locator('.ksel-btn:visible').nth(k)
        if (await kb.isDisabled().catch(() => false)) continue
        try { await kb.click({ timeout: 2000 }) } catch (e) { failures.push(`${tag}/下拉#${k}: 点不到 ${String(e.message).split('\n').filter((x) => /intercept/.test(x)).slice(0, 1).join('')}`); continue }
        await page.waitForTimeout(300)
        const di = await page.evaluate(() => {
          const el = [...document.querySelectorAll('.ap')].pop()
          if (!el) return null
          const r = el.getBoundingClientRect()
          const hit = document.elementFromPoint(r.left + Math.min(r.width / 2, 40), r.top + Math.min(r.height / 2, 14))
          return { hit: !!hit && el.contains(hit), l: r.left, t: r.top, r: r.right, b: r.bottom, vw: innerWidth, vh: innerHeight }
        })
        if (!di) failures.push(`${tag}/下拉#${k}: 点开后没有浮层`)
        else {
          if (!di.hit) failures.push(`${tag}/下拉#${k}: 浮层被盖住`)
          if (di.l < -1 || di.t < -1 || di.r > di.vw + 1 || di.b > di.vh + 1) failures.push(`${tag}/下拉#${k}: 浮层越出视口`)
          if (k === 0) await page.screenshot({ path: path.join(out, 'after', `${tag}.png`) }).catch(() => {})
        }
        await page.keyboard.press('Escape')
        await page.waitForTimeout(120)
      }
    }
    if (errs.length) failures.push(`${lang}-${theme}-${w}: 页面报错 ${[...new Set(errs)].slice(0, 3).join(' | ')}`)
    await ctx.close()
  }
} finally { await browser.close() }
await writeFile(path.join(out, 'diagnostics', 'replace-all.json'), JSON.stringify({ failures, log }, null, 2) + '\n')
console.log(JSON.stringify({ failures: failures.length, sample: failures.slice(0, 30), log: log.slice(0, 20) }, null, 2))
process.exit(failures.length ? 1 : 0)
