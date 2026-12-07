// Run against the Vite mock server on the visual verification machine.
// BASE_URL, PLAYWRIGHT_CORE_MODULE, CHROME_BIN and QUESTION_CARD_EVIDENCE select local resources.
import { mkdir, rm, writeFile } from 'node:fs/promises'
import path from 'node:path'

const origin = process.env.BASE_URL || 'http://127.0.0.1:5761'
const output = path.resolve(process.env.QUESTION_CARD_EVIDENCE || 'question-card-evidence')
const diagnostics = path.join(output, 'diagnostics')
const assertions = path.join(diagnostics, 'assertions.json')
await mkdir(diagnostics, { recursive: true })
await rm(assertions, { force: true })

const { chromium } = await import(process.env.PLAYWRIGHT_CORE_MODULE || 'playwright-core')
const browser = await chromium.launch({ executablePath: process.env.CHROME_BIN, headless: true })
const failures = []
const results = []
const viewports = [{ width: 1440, height: 900 }, { width: 390, height: 844 }]

async function openCard(page, scene, control) {
  const url = new URL('/actions', origin)
  url.search = new URLSearchParams({ mock: '1', task: 'task:t_login', session: 's_lead', chatDemo: scene })
  await page.goto(url.href)
  const ready = page.getByTestId(control)
  const directSwitch = page.getByTestId('stage-to-chat')
  const stageMenu = page.getByTestId('stage-more')
  const modePicker = page.getByTestId('uimode-pick-easy')
  await ready.or(directSwitch).or(stageMenu).or(modePicker).first().waitFor({ timeout: 30000 })
  if (await modePicker.isVisible()) await modePicker.click()
  if (!(await ready.isVisible()) && await stageMenu.isVisible()) await stageMenu.click()
  if (await directSwitch.isVisible()) await directSwitch.click()
  await ready.click()
  await page.evaluate(() => document.fonts.ready)
}

async function measure(page, listID) {
  const list = page.getByTestId(listID)
  await list.waitFor()
  return list.locator('li').evaluateAll((rows) => rows.map((row) => {
    const question = row.querySelector('.cqc-review-q')
    const answer = row.querySelector('.cqc-review-a')
    const questionBox = question.getBoundingClientRect()
    const answerBox = answer.getBoundingClientRect()
    const rowStyle = getComputedStyle(row)
    const answerStyle = getComputedStyle(answer)
    const contentWidth = row.clientWidth - parseFloat(rowStyle.paddingLeft) - parseFloat(rowStyle.paddingRight)
    return {
      question: question.textContent,
      questionBottom: questionBox.bottom,
      answerTop: answerBox.top,
      indent: answerBox.left + parseFloat(answerStyle.paddingLeft) - questionBox.left,
      answerWidth: answerBox.width,
      contentWidth,
    }
  }))
}

try {
  for (const viewport of viewports) {
    const label = `${viewport.width}x${viewport.height}`
    const page = await browser.newPage({ viewport, locale: 'zh-CN' })
    try {
      await openCard(page, 'claude-form-answered', 'chat-question-more')
      const summary = await measure(page, 'chat-question-closed-list')
      await page.screenshot({ path: path.join(output, `${label}-summary.png`) })
      await openCard(page, 'claude-form-review-long', 'chat-question-tab-review')
      const review = await measure(page, 'chat-question-review')
      await page.screenshot({ path: path.join(output, `${label}-review.png`) })
      results.push({ viewport, summary, review })

      if (summary.length < 2 || review.length < 2) failures.push(`${label}: expected multiple questions in each list`)
      for (const [name, rows] of Object.entries({ summary, review })) {
        for (const [index, row] of rows.entries()) {
          const item = `${label}/${name}/${index + 1}`
          if (row.answerTop < row.questionBottom - 0.5) failures.push(`${item}: answer starts beside the question`)
          if (row.contentWidth <= 0 || row.answerWidth < 0.6 * row.contentWidth) failures.push(`${item}: answer is narrower than 60% of the row content`)
        }
      }
      for (const [index, row] of summary.entries()) {
        if (review.some((reference) => Math.abs(reference.indent - row.indent) > 1)) {
          failures.push(`${label}/summary/${index + 1}: answer indent differs from the review list`)
        }
      }
    } catch (error) {
      failures.push(`${label}: ${error.message}`)
    } finally {
      await page.close()
    }
  }
} finally {
  await browser.close()
  await writeFile(assertions, `${JSON.stringify({ passed: failures.length === 0, results, failures }, null, 2)}\n`)
}

if (failures.length) {
  console.error(failures.join('\n'))
  process.exitCode = 1
}
