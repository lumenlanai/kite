// DSH 对话发图几何门：imageConn=false 时加图片前后，输入区与对话区位置高度不变；翻转移出图片后回到原高度。
// BASE_URL、PLAYWRIGHT_CORE_MODULE、CHROME_BIN、GATE_OUT（输出目录）选择本机资源；在 dev mock 页上运行。
import { mkdir, writeFile } from 'node:fs/promises'
import path from 'node:path'

const origin = process.env.BASE_URL || 'http://127.0.0.1:5762'
const out = path.resolve(process.env.GATE_OUT || 'gate-out')
await mkdir(out, { recursive: true })
const { chromium } = await import(process.env.PLAYWRIGHT_CORE_MODULE || 'playwright-core')
const browser = await chromium.launch({ executablePath: process.env.CHROME_BIN, headless: true })
const PNG = Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==', 'base64')
const failures = []
const results = []
const check = (ok, msg) => { if (!ok) failures.push(msg) }

async function boxes(page) {
  return page.evaluate(() => {
    const r = (sel) => { const e = document.querySelector(sel); if (!e) return null; const b = e.getBoundingClientRect(); return { top: +b.top.toFixed(1), height: +b.height.toFixed(1), bottom: +b.bottom.toFixed(1) } }
    return {
      composer: r('[data-testid="chat-composer"]'),
      input: r('[data-testid="chat-composer-input"]'),
      imageNote: !!document.querySelector('[data-testid="chat-composer-image-note"]'),
      toasts: [...document.querySelectorAll('[data-testid="toast"]')].map((e) => e.textContent.trim()),
      thumbs: document.querySelectorAll('[data-testid="chat-composer"] img, [data-testid="chat-composer"] [data-testid^="chat-composer-att"]').length,
    }
  })
}
const same = (a, b) => a && b && a.top === b.top && a.height === b.height

for (const viewport of [{ width: 1440, height: 900 }, { width: 390, height: 844 }]) {
  const label = `${viewport.width}x${viewport.height}`
  const page = await browser.newPage({ viewport, locale: 'zh-CN' })
  try {
    const url = new URL('/actions', origin)
    url.search = new URLSearchParams({ mock: '1', task: 'task:t_login', session: 's_lead', chatDemo: 'dsh-layout' })
    await page.goto(url.href)
    const composer = page.getByTestId('chat-composer')
    const easy = page.getByTestId('uimode-pick-easy')
    const toChat = page.getByTestId('stage-to-chat')
    const more = page.getByTestId('stage-more')
    await composer.or(easy).or(toChat).or(more).first().waitFor({ timeout: 30000 })
    if (await easy.isVisible()) await easy.click()
    if (!(await composer.isVisible()) && (await more.isVisible())) await more.click()
    if (await toChat.isVisible()) await toChat.click()
    await composer.waitFor({ timeout: 30000 })
    await page.evaluate(() => document.fonts.ready)
    const setConn = (value) => page.evaluate(async (v) => {
      const { useFleetStore } = await import('/src/stores/fleet.ts')
      const f = useFleetStore()
      const s = f.sessions.find((x) => x.id === 's_lead') ?? f.sessions[0]
      f.upsertSession({ ...s, transport: 'acp', runtimeOptions: { ...(s.runtimeOptions ?? {}), model: s.runtimeOptions?.model ?? 'deepseek-v4', source: 'startup', at: new Date().toISOString(), imageConn: v } })
      return s.id
    }, value)
    const pick = (name) => page.getByTestId('chat-composer-file').setInputFiles({ name, mimeType: 'image/png', buffer: PNG })

    // 阶段 1：发不了图（imageConn=false），加图片 → 不进附件、弹浮层、版面不变
    const sid = await setConn(false)
    await page.waitForTimeout(300)
    const before = await boxes(page)
    await pick('a.png')
    await page.waitForTimeout(400)
    const afterReject = await boxes(page)
    await page.screenshot({ path: path.join(out, `${label}-rejected.png`) })
    check(afterReject.toasts.length >= 1, `${label}: 拒收图片时没有浮层提示`)
    check(afterReject.thumbs === before.thumbs, `${label}: 拒收后输入区出现了附件缩略图`)
    check(!afterReject.imageNote, `${label}: 输入区仍有 chat-composer-image-note 提示行`)
    check(same(before.composer, afterReject.composer), `${label}: 拒收图片前后输入区位置/高度变了 ${JSON.stringify([before.composer, afterReject.composer])}`)
    check(same(before.input, afterReject.input), `${label}: 拒收图片前后输入框位置/高度变了`)

    // 阶段 2：能发图（imageConn=true）→ 图片进附件；再翻成 false → 图片被移出，高度回到阶段 1
    await setConn(true)
    await page.waitForTimeout(300)
    await pick('b.png')
    await page.waitForTimeout(500)
    const withImage = await boxes(page)
    await page.screenshot({ path: path.join(out, `${label}-with-image.png`) })
    check(withImage.thumbs > before.thumbs, `${label}: 能发图时图片没有进附件`)
    await setConn(false)
    await page.waitForTimeout(500)
    const flipped = await boxes(page)
    await page.screenshot({ path: path.join(out, `${label}-flipped.png`) })
    check(flipped.thumbs === before.thumbs, `${label}: 翻转后附件里仍有图片`)
    check(flipped.toasts.length >= 1, `${label}: 翻转移出图片时没有浮层提示`)
    check(same(before.composer, flipped.composer), `${label}: 翻转移出后输入区没有回到原高度 ${JSON.stringify([before.composer, flipped.composer])}`)
    results.push({ viewport: label, sessionId: sid, before, afterReject, withImage, flipped })
  } catch (error) {
    failures.push(`${label}: ${error.message}`)
  } finally {
    await page.close()
  }
}
await browser.close()
await writeFile(path.join(out, 'assertions.json'), `${JSON.stringify({ passed: failures.length === 0, failures, results }, null, 2)}\n`)
console.log(JSON.stringify({ passed: failures.length === 0, failures }, null, 2))
if (failures.length) process.exitCode = 1
