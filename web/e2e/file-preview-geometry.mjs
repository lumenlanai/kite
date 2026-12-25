// 文件预览几何门（真浏览器，dev mock 页）：
//   · 打开 PDF 不翻页，第一页就有内容；换一份、连续翻页、加载途中关掉都对；
//   · PDF、图片、音视频、文件卡、加载提示矮于可视区时上下居中，更高时能滚到最顶和最底；文本从顶部开始；
//   · 预览弹窗的大小与位置不随内容变。
// 入口两处：设备页「文件管理」（桌面是右栏，窄屏是弹窗）与对话里的文件链接（弹窗）。
// 环境变量：BASE_URL、PLAYWRIGHT_CORE_MODULE、GATE_OUT（输出目录）。有断言失败时退出码为 1。
import { mkdir } from 'node:fs/promises'
import path from 'node:path'

const origin = process.env.BASE_URL || 'http://127.0.0.1:5761'
const out = path.resolve(process.env.GATE_OUT || 'file-preview-gate')
await mkdir(out, { recursive: true })
const { chromium } = await import(process.env.PLAYWRIGHT_CORE_MODULE || 'playwright-core')
const browser = await chromium.launch({ headless: true })
const failures = []
let checks = 0
const check = (ok, msg) => (checks++, ok || failures.push(msg))

// 每页整页涂一种颜色的 PDF：看画布中心的颜色就知道画的是哪一份、哪一页。
const RGB = { red: '255,0,0', green: '0,255,0', blue: '0,0,255' }
function pdf(height, ...colors) {
  const objs = ['<< /Type /Catalog /Pages 2 0 R >>', `<< /Type /Pages /Kids [${colors.map((_, i) => `${3 + i * 2} 0 R`).join(' ')}] /Count ${colors.length} >>`]
  colors.forEach((c, i) => {
    const draw = `${RGB[c].replaceAll('255', '1').replaceAll(',', ' ')} rg 0 0 200 ${height} re f`
    objs.push(`<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 ${height}] /Resources << >> /Contents ${4 + i * 2} 0 R >>`, `<< /Length ${draw.length} >>\nstream\n${draw}\nendstream`)
  })
  let body = '%PDF-1.4\n'
  const at = objs.map((o, i) => { const n = body.length; body += `${i + 1} 0 obj\n${o}\nendobj\n`; return n })
  const xref = body.length
  body += `xref\n0 ${objs.length + 1}\n0000000000 65535 f \n${at.map((n) => `${String(n).padStart(10, '0')} 00000 n \n`).join('')}trailer\n<< /Size ${objs.length + 1} /Root 1 0 R >>\nstartxref\n${xref}\n%%EOF\n`
  return Buffer.from(body).toString('base64')
}
const PDFS = { 'short.pdf': pdf(100, 'red'), 'tall.pdf': pdf(1500, 'blue'), 'pages.pdf': pdf(100, 'red', 'green', 'blue') }
// 演示文件里补上这几份 PDF 和一个一直取不到的文件；对话里只有一个可点的链接，用 __previewAs 指定它打开哪一份。
const EXTRA = `
;{ const pdfs = ${JSON.stringify(PDFS)}, read = mockFileRead
ROOT_ENTRIES.push(...[...Object.keys(pdfs), 'slow.md'].map((name) => ({ name, size: 900, mtime: MTIME, isDir: false })))
mockFileRead = (p) => {
  const name = window.__previewAs ?? p.relPath
  if (name === 'slow.md') return new Promise(() => {})
  if (pdfs[name]) return { reqId: p.reqId, machineId: p.machineId, status: 'ok', name, kind: 'pdf', contentB64: pdfs[name], mimeType: 'application/pdf', size: 900 }
  return read({ ...p, relPath: name })
} }`

// 内容与它所在可视区上下边缘的距离。
const gaps = (page, area, item) => page.evaluate(([a, i]) => {
  const [A, I] = [a, i].map((s) => document.querySelector(s).getBoundingClientRect())
  return { top: I.top - A.top, bottom: A.bottom - I.bottom }
}, [area, item])
const [PDF_AREA, CANVAS] = ['.pdf-canvas-wrap', '.pdf-canvas-wrap canvas']
const CENTERED = [
  ['slow.md', '.fp-body', '[data-testid="file-preview-loading"]'],
  ['short.pdf', PDF_AREA, CANVAS],
  ['sample.png', '.fp-body', '.fp-image'],
  ['clip.mp4', '.fp-body', '.fp-video'],
  ['voice.mp3', '.fp-body', '.fp-audio'],
  ['archive.zip', '.fp-body', '[data-testid="preview-fallback"]'],
]

async function run(host, width, theme) {
  const [label, height] = [`${host}-${width}-${theme}`, width === 390 ? 844 : 900]
  const modal = host === 'chat' || width === 390
  const page = await browser.newPage({ viewport: { width, height }, locale: 'zh-CN', colorScheme: theme })
  page.setDefaultTimeout(30_000)
  const errors = []
  page.on('pageerror', (e) => errors.push(e.message))
  const painted = (color, what) => page.waitForFunction(([s, want]) => {
    const c = document.querySelector(s)
    return c && [...c.getContext('2d').getImageData(c.width >> 1, c.height >> 1, 1, 1).data].slice(0, 3).join() === want
  }, [CANVAS, RGB[color]], { timeout: 8000 }).then(() => check(true), () => check(false, `${label}: ${what}没有内容或画错了页`))
  try {
    await page.route('**/src/api/mockFiles.ts*', async (r) => { const res = await r.fetch(); await r.fulfill({ response: res, body: (await res.text()) + EXTRA }) })
    await page.route('**/mock-sample.mp4', () => {}) // 一直在取：播放器停在默认大小
    const query = host === 'chat' ? { task: 'task:t_login', session: 's_lead', chatPathLinks: '1' } : { machine: 'PC-A', files: '1' }
    await page.goto(`${origin}/${host === 'chat' ? 'actions' : 'devices'}?${new URLSearchParams({ mock: '1', ...query })}`)
    await page.addLocatorHandler(page.locator('.tut-skip'), (skip) => skip.click())
    const [easy, more, toChat] = ['uimode-pick-easy', 'stage-more', 'stage-to-chat'].map((id) => page.getByTestId(id))
    const row = (name) => (host === 'chat' ? page.locator('.md-path.ok[data-testid="chat-path-link"]').first() : page.locator('.fd-row', { has: page.getByTitle(name, { exact: true }) }))
    await row('short.pdf').or(easy).or(more).or(toChat).first().waitFor()
    if (await easy.isVisible()) await easy.click()
    if (host === 'chat' && !(await row().isVisible()) && (await more.isVisible())) await more.click()
    if (host === 'chat' && (await toChat.isVisible())) await toChat.click()
    const close = async () => {
      if (!modal) return
      await page.locator('.fp-modal-card .fp-head .fp-btn').last().click()
      await page.locator('.fp-modal-card').waitFor({ state: 'detached' })
      await page.waitForTimeout(450) // 刚关掉的一小段时间里不会再打开
    }
    const open = async (name) => {
      if (host === 'chat') await page.evaluate((n) => { window.__previewAs = n }, name)
      await row(name).click()
    }

    for (const [name, area, item] of CENTERED) {
      await open(name)
      await page.locator(item).waitFor()
      if (name === 'short.pdf') await painted('red', '第一页')
      if (name === 'sample.png') await page.waitForFunction((s) => document.querySelector(s).naturalWidth > 0, item)
      const g = await gaps(page, area, item)
      check(g.top >= 0 && Math.abs(g.top - g.bottom) <= 1, `${label}: ${name} 没有上下居中 ${JSON.stringify(g)}`)
      if (modal) {
        const b = await page.locator('.fp-modal-card').boundingBox()
        check(Math.abs(b.width - Math.min(900, width * 0.9)) <= 1 && Math.abs(b.height - height * 0.8) <= 1 && Math.abs(b.y * 2 + b.height - height) <= 1, `${label}: ${name} 弹窗大小或位置变了 ${JSON.stringify(b)}`)
      }
      await page.screenshot({ path: path.join(out, `${label}-${name}.png`) })
      if (modal && name === 'archive.zip') {
        await page.setViewportSize({ width, height: 260 })
        const tall = await gaps(page, area, item)
        check(tall.bottom < 0 && tall.top >= 0, `${label}: 文件卡比可视区高时顶部被裁 ${JSON.stringify(tall)}`)
        await page.setViewportSize({ width, height })
      }
      await close()
    }

    await open('tall.pdf')
    await painted('blue', '换另一份 PDF 后第一页')
    const top = await gaps(page, PDF_AREA, CANVAS)
    await page.locator(PDF_AREA).evaluate((e) => { e.scrollTop = e.scrollHeight })
    const end = await gaps(page, PDF_AREA, CANVAS)
    check(Math.abs(top.top) <= 1 && top.bottom < -100 && Math.abs(end.bottom) <= 1, `${label}: 高 PDF 滚不到顶或底 ${JSON.stringify([top, end])}`)
    await close()

    await open('pages.pdf')
    await page.locator('.pdf-btn').last().waitFor()
    await page.evaluate(() => { const next = [...document.querySelectorAll('.pdf-btn')].at(-1); next.click(); next.click() })
    await painted('blue', '连续翻到第 3 页')
    await close()

    await open('readme.md')
    await page.locator('.fp-body .markdown-body, .fp-body .fp-code').first().waitFor()
    const text = await gaps(page, '.fp-body', '.fp-body > *')
    check(text.top >= 0 && text.top <= 24, `${label}: 文本没有从顶部开始 ${JSON.stringify(text)}`)
    await close()

    await open('tall.pdf')
    await page.locator('.fp-pdf-wrap').waitFor()
    await close()
    check(!errors.length, `${label}: 页面报错 ${errors.join('；')}`)
  } catch (e) {
    failures.push(`${label}: ${e.message}`)
    await page.screenshot({ path: path.join(out, `${label}-failed.png`) }).catch(() => {})
  }
  await page.close()
}

for (const [host, theme] of [['files', 'light'], ['files', 'dark'], ['chat', 'light']]) await Promise.all([1440, 390].map((width) => run(host, width, theme)))
await browser.close()
console.log(`文件预览几何门：${checks} 条断言，${failures.length} 条失败`)
for (const f of failures) console.log(`  ✗ ${f}`)
process.exit(failures.length ? 1 : 0)
