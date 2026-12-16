// 调试页体重门（只在 CI 跑）：dev:show 模式下冷缓存加载预览页与整页，量请求数、正文字节与内联 sourcemap，对照 dev-weight.budget.json。
// 另有两条行为断言：预览页不加载整个应用，且 /api、/ws 一个都没发出去；普通 `pnpm dev` 仍内联 sourcemap。
// 用法：pnpm dev:show --host 127.0.0.1 --port 5764 --strictPort & ，pnpm dev --host 127.0.0.1 --port 5765 --strictPort & ，再
//   PLAYWRIGHT_CORE_MODULE=<playwright-core/index.mjs> BASE_URL=http://127.0.0.1:5764 PLAIN_URL=http://127.0.0.1:5765 GATE_OUT=<目录> node e2e/dev-weight.mjs
// 有断言失败时退出码为 1，量到的数字与失败清单都在 GATE_OUT/result.json。
import { mkdir, readFile, writeFile } from 'node:fs/promises'
import path from 'node:path'

const { chromium } = await import(process.env.PLAYWRIGHT_CORE_MODULE || 'playwright-core')
const base = (process.env.BASE_URL || 'http://127.0.0.1:5764').replace(/\/+$/, '')
const plain = (process.env.PLAIN_URL || 'http://127.0.0.1:5765').replace(/\/+$/, '')
const out = path.resolve(process.env.GATE_OUT || 'dev-weight-gate')
const budget = JSON.parse(await readFile(new URL('./dev-weight.budget.json', import.meta.url), 'utf8'))
await mkdir(out, { recursive: true })
const failures = []
const measured = {}
let checks = 0
const check = (ok, msg) => (checks++, ok || failures.push(msg))
const MB = (n) => `${(n / 1048576).toFixed(2)} MB`
const finish = async (note) => {
  failures.slice(0, 40).forEach((f) => console.log(`  ✗ ${f}`))
  console.log(`共 ${checks} 条断言，${failures.length} 条失败${note ? `；${note}` : ''}`)
  await writeFile(path.join(out, 'result.json'), JSON.stringify({ checks, failures, measured, note }, null, 2)).catch(() => undefined)
  process.exit(failures.length || note ? 1 : 0)
}
setTimeout(() => void finish('超时'), 4 * 60_000)

const browser = await chromium.launch({ args: ['--no-sandbox', '--disable-dev-shm-usage', '--disable-3d-apis'] })

/** 冷缓存打开一个地址：新开 context，收集每个响应的正文字节、请求地址与 js 里内联 sourcemap 的字节。 */
async function load(url, ready) {
  const context = await browser.newContext({ viewport: { width: 1366, height: 860 }, locale: 'zh-CN' })
  const page = await context.newPage()
  const seen = { bytes: 0, requests: 0, dataMapBytes: 0, urls: [] }
  const pending = []
  page.on('requestfinished', (request) => pending.push((async () => {
    const response = await request.response()
    const body = response ? await response.body().catch(() => Buffer.alloc(0)) : Buffer.alloc(0)
    seen.requests++
    seen.bytes += body.length
    seen.urls.push(new URL(request.url()).pathname)
    if (response && /javascript/.test(response.headers()['content-type'] ?? '')) {
      for (const m of body.toString('utf8').matchAll(/\/\/# sourceMappingURL=data:[^\n]*/g)) seen.dataMapBytes += Buffer.byteLength(m[0])
    }
  })()))
  await page.goto(url, { waitUntil: 'networkidle', timeout: 120_000 })
  await ready(page)
  await page.waitForLoadState('networkidle')
  await Promise.all(pending)
  return { page, context, seen }
}

try {
  // 场景 A：只改一个组件时推给用户看的预览页。
  const a = await load(`${base}/preview.html?scene=agent-mark`, (page) => page.waitForSelector('[data-testid="agent-mark"]', { timeout: 60_000 }))
  measured.preview = { bytes: a.seen.bytes, requests: a.seen.requests, dataMapBytes: a.seen.dataMapBytes }
  console.log(`预览页：${a.seen.requests} 个请求，${MB(a.seen.bytes)}，内联 sourcemap ${MB(a.seen.dataMapBytes)}`)
  check(a.seen.bytes <= budget.preview.maxBytes, `预览页 ${MB(a.seen.bytes)} 超过 ${MB(budget.preview.maxBytes)}`)
  check(a.seen.requests <= budget.preview.maxRequests, `预览页 ${a.seen.requests} 个请求，超过 ${budget.preview.maxRequests}`)
  check(a.seen.dataMapBytes <= budget.dataMapBytes, `预览页内联 sourcemap ${MB(a.seen.dataMapBytes)} 超过 ${MB(budget.dataMapBytes)}`)
  for (const heavy of ['/src/App.vue', '/src/router/index.ts', '/src/components/ConsoleShell.vue']) {
    check(!a.seen.urls.includes(heavy), `预览页不该加载 ${heavy}`)
  }
  check(!a.seen.urls.some((p) => p.startsWith('/api/') || p.startsWith('/ws')), '预览页发出了 /api 或 /ws 请求，应当在页内被拦下')
  const marks = await a.page.evaluate(() => [...document.querySelectorAll('figure[data-case]')].map((f) => ({
    name: f.getAttribute('data-case'), mark: !!f.querySelector('[data-testid="agent-mark"]'), icon: f.querySelector('img.lg')?.getAttribute('src') ?? '',
  })))
  check(marks.length === 5 && marks.every((m) => m.mark), `参照场景每个状态都该渲染出标识：${JSON.stringify(marks)}`)
  check((marks.find((m) => m.name === 'claude-working')?.icon ?? '').includes('/icons/agents/claude-code'), 'claude-working 该用登记的图标，不是通用字形')
  await a.context.close()

  // 场景 B：整页（推给用户看「整页里的样子」）。
  const b = await load(`${base}/actions?mockAgentIcons=1`, (page) => page.waitForSelector('#app *', { timeout: 60_000 }))
  measured.page = { bytes: b.seen.bytes, requests: b.seen.requests, dataMapBytes: b.seen.dataMapBytes }
  console.log(`整页：${b.seen.requests} 个请求，${MB(b.seen.bytes)}，内联 sourcemap ${MB(b.seen.dataMapBytes)}`)
  check(b.seen.bytes <= budget.page.maxBytes, `整页 ${MB(b.seen.bytes)} 超过 ${MB(budget.page.maxBytes)}`)
  check(b.seen.requests <= budget.page.maxRequests, `整页 ${b.seen.requests} 个请求，超过 ${budget.page.maxRequests}`)
  check(b.seen.dataMapBytes <= budget.dataMapBytes, `整页内联 sourcemap ${MB(b.seen.dataMapBytes)} 超过 ${MB(budget.dataMapBytes)}`)
  await b.context.close()

  // 场景 C：普通 pnpm dev 不变，照常内联 sourcemap（成员排障要用）。
  const text = await (await fetch(`${plain}/src/main.ts`)).text()
  const inlined = /\/\/# sourceMappingURL=data:application\/json;base64,/.test(text)
  measured.plainInlinesSourcemap = inlined
  check(inlined, '普通 pnpm dev 应当内联 sourcemap')
  await finish()
} catch (error) {
  failures.push(`脚本出错：${error instanceof Error ? error.stack ?? error.message : String(error)}`)
  await finish()
} finally {
  await browser.close().catch(() => undefined)
}
