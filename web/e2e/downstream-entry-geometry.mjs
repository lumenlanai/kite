import { mkdir, writeFile } from 'node:fs/promises'
import path from 'node:path'
import { checkConvFrame, measureConvFrame } from './fixtures/conv-frame.mjs'

const origin = process.env.DOWNSTREAM_BASE_URL
if (!origin) throw new Error('DOWNSTREAM_BASE_URL is required')
const url = new URL('/actions?mock=1&task=task:t_login&session=s_lead&chatDemo=dsh-layout', origin)
const out = path.resolve(process.env.GATE_OUT || 'downstream-entry-gate')
await mkdir(out, { recursive: true })
const { chromium } = await import(process.env.PLAYWRIGHT_CORE_MODULE || 'playwright-core')
const browser = await chromium.launch({ args: ['--no-sandbox', '--disable-dev-shm-usage', '--disable-3d-apis'] })
const failures = []
let checks = 0
const check = (ok, message) => {
  checks++
  if (!ok) failures.push(message)
}

try {
  for (const viewport of [{ width: 1440, height: 900 }, { width: 390, height: 844 }]) {
    for (const collapsed of ['1', '0']) {
      const tag = `${viewport.width}-${collapsed === '1' ? 'collapsed' : 'expanded'}`
      const page = await browser.newPage({ viewport })
      try {
        await page.addInitScript((value) => localStorage.setItem('kite.conv.asideCollapsed', value), collapsed)
        await page.goto(url.href)
        const composer = page.getByTestId('chat-composer')
        const easy = page.getByTestId('uimode-pick-easy')
        const toChat = page.getByTestId('stage-to-chat')
        const more = page.getByTestId('stage-more')
        await composer.or(easy).or(toChat).or(more).first().waitFor({ timeout: 30_000 })
        if (await easy.isVisible()) await easy.click()
        if (!(await composer.isVisible()) && (await more.isVisible())) await more.click()
        if (await toChat.isVisible()) await toChat.click()
        await composer.waitFor({ timeout: 30_000 })
        await page.waitForTimeout(500)
        check(await page.locator('script[src="/src/main.ts"]').count() === 0, `${tag}: loaded /src/main.ts`)
        checkConvFrame(await measureConvFrame(page), tag, viewport, check)
      } catch (error) {
        failures.push(`${tag}: ${error.stack || error}`)
      } finally {
        try {
          await page.screenshot({ path: path.join(out, `${tag}.png`) })
        } catch (error) {
          failures.push(`${tag}: screenshot failed: ${error.message}`)
        }
        await page.close()
      }
    }
  }
} finally {
  await browser.close()
}

const result = { checks, failures }
await writeFile(path.join(out, 'result.json'), JSON.stringify(result, null, 2) + '\n')
console.log(JSON.stringify(result, null, 2))
if (failures.length > 0) process.exitCode = 1
