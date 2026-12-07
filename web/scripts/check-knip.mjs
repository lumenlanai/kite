#!/usr/bin/env node
/**
 * G-K1（网页）：knip 死代码报告 + 基线。
 *
 * 两遍扫描，各取所长：
 *   · --production（不把测试当入口）：找「只有测试在引用」的死文件与未使用依赖——
 *     审计 L1 点名的 9 个文件（ChecklistLauncher / OnboardingTour / MobileShell …）正是这样漏掉的；
 *   · 默认模式（测试也算使用者）：找真正没人用的导出。
 * 未使用的导出类型太吵（只被类型位置引用），不进守门。
 *
 * 模式与基线同其它守门：scripts/guards/modes.json 的 G-K1（report / enforce），
 * 基线 scripts/guards/baselines/G-K1-knip.json。
 *   node scripts/check-knip.mjs                    # 对照基线，报告新增
 *   node scripts/check-knip.mjs --update-baseline  # 把现状写成基线
 */
import { execFileSync } from 'node:child_process'
import { existsSync, mkdirSync, readFileSync, writeFileSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'

const webRoot = join(dirname(fileURLToPath(import.meta.url)), '..')
const guardsDir = join(webRoot, '..', 'scripts', 'guards')
const baselinePath = join(guardsDir, 'baselines', 'G-K1-knip.json')

function runKnip(extraArgs) {
  let out
  try {
    // 直接用 node 跑 knip 的入口：CI 里 pnpm 是 `npx pnpm@x` 点名版本，这里不依赖 PATH 上的 pnpm。
    out = execFileSync(process.execPath, [join(webRoot, 'node_modules', 'knip', 'bin', 'knip.js'), '--no-progress', '--reporter', 'json', ...extraArgs], {
      cwd: webRoot,
      encoding: 'utf8',
      maxBuffer: 64 * 1024 * 1024,
      stdio: ['ignore', 'pipe', 'pipe'],
    })
  } catch (error) {
    // knip 发现问题时退出码非 0，但 stdout 里仍有完整 JSON。
    out = error.stdout
    if (!out) throw error
  }
  return JSON.parse(out).issues ?? []
}

export function collect(production, normal) {
  const keys = new Set()
  for (const issue of production) {
    for (const f of issue.files ?? []) keys.add(`file::${issue.file}`)
    for (const d of [...(issue.dependencies ?? []), ...(issue.devDependencies ?? [])]) keys.add(`dependency::${d.name}`)
    for (const u of issue.unlisted ?? []) keys.add(`unlisted::${u.name}`)
  }
  for (const issue of normal) {
    for (const e of issue.exports ?? []) keys.add(`export::${issue.file}::${e.name}`)
  }
  return keys
}

function mode() {
  try {
    const modes = JSON.parse(readFileSync(join(guardsDir, 'modes.json'), 'utf8'))
    return modes['G-K1'] === 'enforce' ? 'enforce' : 'report'
  } catch {
    return 'report'
  }
}

function loadBaseline() {
  if (!existsSync(baselinePath)) return new Set()
  return new Set(JSON.parse(readFileSync(baselinePath, 'utf8')).keys)
}

if (process.argv[1] === fileURLToPath(import.meta.url)) {
  try {

    const keys = collect(runKnip(['--production']), runKnip([]))
    if (process.argv.includes('--update-baseline')) {
      mkdirSync(dirname(baselinePath), { recursive: true })
      writeFileSync(baselinePath, JSON.stringify({ gate: 'G-K1-knip', keys: [...keys].sort() }, null, 2) + '\n')
      console.log(`G-K1 knip: 基线已更新（${keys.size} 条）`)
      process.exit(0)
    }
    const base = loadBaseline()
    const fresh = [...keys].filter((k) => !base.has(k)).sort()
    const stale = [...base].filter((k) => !keys.has(k)).sort()
    const level = mode() === 'enforce' ? 'error' : 'warning'
    console.log(`G-K1 knip [${mode()}]: 违例 ${keys.size}，基线容忍 ${keys.size - fresh.length}，新增 ${fresh.length}，陈旧基线 ${stale.length}`)
    const gh = process.env.GITHUB_ACTIONS === 'true'
    const say = (msg) => console.log(gh ? `::${level} title=G-K1 knip::${msg}` : `  [${level}] ${msg}`)
    for (const k of fresh) say(`死代码：${k}（没人引用就删，确有用处改成真实引用）`)
    for (const k of stale) say(`基线条目已不再违例，请从 baselines/G-K1-knip.json 删除：${k}`)
    if (mode() === 'enforce' && (fresh.length || stale.length)) process.exit(1)

  } catch (error) {
    // 报告模式下，工具自己的故障不能挡住所有 PR；阻断模式照常失败。
    if (process.argv.includes('--update-baseline') || mode() === 'enforce') throw error
    console.log(`::warning title=G-K1 knip::knip 检查运行出错（报告模式不阻断，请修工具）: ${error.message}`)
  }
}
