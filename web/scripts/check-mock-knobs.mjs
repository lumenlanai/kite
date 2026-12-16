// 示例数据的网址开关（?mockXxx=）数量只减不增：新的界面状态写成预览场景（src/preview/scenes），不再加开关。
// 统计范围：src/api/config.ts、src/api/machine.ts 与 src/api/**/*mock*.ts 里从 location.search 读到的参数名（get / has），去重后计数。
// 超过 scripts/mock-knobs.baseline.json 里的数量就失败；少了提示把基线改小。
import { readFileSync, readdirSync } from 'node:fs'
import { join } from 'node:path'
import { fileURLToPath } from 'node:url'

const root = fileURLToPath(new URL('../', import.meta.url))
const api = join(root, 'src/api')
const isSource = (f) => f.endsWith('.ts') && !f.endsWith('.test.ts')
const wanted = (f) => ['config.ts', 'machine.ts'].includes(f) || /mock/i.test(f.split('/').pop())

const names = new Set()
for (const rel of readdirSync(api, { recursive: true }).filter((f) => isSource(f) && wanted(f))) {
  const text = readFileSync(join(api, rel), 'utf8')
  const source = '(?:window\\.)?location\\.search'
  // 直接 new URLSearchParams(location.search).get('x')，或先放进变量再 get('x')。
  const holders = [`new URLSearchParams\\(${source}\\)`]
  for (const m of text.matchAll(new RegExp(`(?:const|let|var)\\s+(\\w+)\\s*=\\s*new URLSearchParams\\(${source}\\)`, 'g'))) holders.push(`\\b${m[1]}`)
  const read = new RegExp(`(?:${holders.join('|')})\\s*\\.(?:get|has)\\(\\s*['"]([\\w-]+)['"]`, 'g')
  for (const m of text.matchAll(read)) names.add(m[1])
}

const { count } = JSON.parse(readFileSync(new URL('./mock-knobs.baseline.json', import.meta.url), 'utf8'))
if (names.size > count) {
  console.error(`mock 网址开关 ${names.size} 个，超过基线 ${count}：新的界面状态请写成预览场景（src/preview/scenes），不要再加开关。`)
  console.error([...names].sort().join(' '))
  process.exit(1)
}
if (names.size < count) console.log(`mock 网址开关只剩 ${names.size} 个（基线 ${count}）：请把 scripts/mock-knobs.baseline.json 的 count 改小。`)
else console.log(`mock 网址开关 ${names.size} 个，与基线一致。`)
