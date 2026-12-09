#!/usr/bin/env node
/**
 * 正常构建的产物里不许有演示服务（XKW6 性能裁定）：对话页性能门的演示数据与夹具（src/api/mockNav.ts）只该出现在
 * `vite build --mode perf` 的 dist-perf 里，发布产物（vite build → dist）里一处都不能有。
 *
 * 用 mockNav 里只有它才有的几个标识去搜产物的 .js / .html：夹具地址、首屏计时的打点名、演示对话的条目编号前缀；
 * 另有识别质量门测量页（e2e/select-gate.ts，只在 `vite build --mode selectgate` 的 dist-selectgate 里）挂的 `__selectGate`。
 * 产物目录不存在或里面一个 .js 都没有时同样失败（不在没构建的情况下空跑通过）。
 *
 * 用法：pnpm build && node scripts/check-no-perf-mock.mjs [产物目录，默认 dist]   # 有命中就退出码 1
 */
import { readdirSync, readFileSync, statSync } from 'node:fs'
import { join, relative, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'

const webRoot = resolve(fileURLToPath(new URL('..', import.meta.url)))
const dir = resolve(webRoot, process.argv[2] ?? 'dist')
const MARKERS = ['/__perf/fixture.json', 'kite-mock:fixture', 'nl:turn:', 'perf-large', '__selectGate', 'chatReplay', '__kiteReplay']

function* walk(d) {
  for (const name of readdirSync(d)) {
    const p = join(d, name)
    if (statSync(p).isDirectory()) yield* walk(p)
    else if (/\.(js|mjs|html)$/.test(name)) yield p
  }
}

let files = 0
let scripts = 0
const hits = []
try {
  for (const f of walk(dir)) {
    files++
    if (/\.m?js$/.test(f)) scripts++
    const text = readFileSync(f, 'utf8')
    for (const m of MARKERS) if (text.includes(m)) hits.push(`${relative(webRoot, f)}: ${m}`)
  }
} catch (e) {
  console.error(`check-no-perf-mock: 读不到产物目录 ${relative(webRoot, dir) || dir}（先 vite build）：${e.message}`)
  process.exit(1)
}
if (!scripts) {
  console.error(`check-no-perf-mock: ${relative(webRoot, dir)} 里没有 .js 产物（先 vite build）`)
  process.exit(1)
}
if (hits.length) {
  console.error(`check-no-perf-mock: 正常构建的产物里出现了演示服务（只该在 vite build --mode perf 的 dist-perf 里）：\n  ${hits.join('\n  ')}`)
  process.exit(1)
}
console.log(`check-no-perf-mock: ok（${relative(webRoot, dir)}，${files} 个文件，${MARKERS.length} 个标识都没有）`)
