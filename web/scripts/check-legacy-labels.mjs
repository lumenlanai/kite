#!/usr/bin/env node
/**
 * 旧叫法不许回来。
 *
 * 这几个叫法随「行动列表不分类 / 唯一的新建」一并去掉了，界面上再出现就是缺陷：
 *   - 行动列表的分类标签「代号行动 / 会话」（en: Codenamed / Sessions），连同 actionNav.filter.codename|light|terminals 这几个键；
 *   - 「显示终端」（en: Show terminal(s)）；
 *   - 「跨机呼叫」（en: Cross-machine call）——现在是「新建」里的 @机器；
 *   - 「控制其它机器」（en: Control other machines）。
 *
 * 另有几条「技术话不许进界面」的规则（设备设置里「远程执行命令」曾直接露出环境变量名与 RCE / daemon）：
 *   - 环境变量名 KITE_DAEMON_ALLOW_SHELL：文案里只说「这台电脑允许远程执行命令」，要用户敲的命令放进步骤块；
 *   - 「RCE」；
 *   - 「接入程序」/ connector：电脑上常驻的那个东西对用户就叫「云鸢」（Kite），一个概念一个叫法；
 *   - 「动静留在成员动态里」：成员动态的浮钮与抽屉已拿掉，不能再指向它；
 *   - 文案里单独出现的 daemon（中英文都算；用户看到的是「云鸢」/ Kite），以及 relay（Kite 的服务端对用户不是一个要认的名字）。
 *     程序名 kite-daemon、文件名 daemon.env、注册名 KiteDaemon 是用户真要认的名字，不算。
 * 步骤块里的命令（含 KITE_DAEMON_ALLOW_SHELL=1）放在 src/util/osCommands.ts，不在扫描范围内，这就是它们的白名单；
 * 往 i18n 文案或模板里写这些词一律算命中。
 *
 * 扫两处用户眼前的文字，命中任何一条退出码 1：
 *   1. src/i18n/*.ts 与 src/content/*.ts（帮助文案）里的文案（去掉注释之后逐行扫）；
 *   2. src/**\/*.vue 的 <template>（去掉 HTML 注释之后扫：可见文字、title / placeholder / aria-label 等属性、模板里的字面量都算）。
 * 不扫：注释、测试文件、<script> 与 .ts 里给智能体的提示词常量（例如 util/crossMachineMention.ts）——那不是界面文案。
 * 确有理由保留的登记在 scripts/legacy-label-allow.json，写明理由：{ "i18n": { 文案键: 理由 }, "vue": { 相对 src 的文件: 理由 } }。
 *
 * ——叫法术语表（C25「行动」改叫「会话」）——
 * 在上面这些「旧叫法」之外，再按仓根 scripts/naming/terms.json（单一来源，Go 侧扫描测试共读）加四条检查，
 * 对象同样是用户眼前的文案（src/i18n、src/content 的中英文，.vue 模板里的字面量只查第 1 条）：
 *   1. 退役词（retired）：「行动 / 分路 / 主对话 / 任务对话 / 执行体 / n 路…」、英文 action / lane / main|task conversation 不许出现，
 *      报文案键、原文、命中词与对照表里的新叫法；
 *   2. 中英配对（pairs）：同一个键，中文说「会话」英文就不能是 conversation，中文说「对话」英文就不能是 session——
 *      正则分不出「会话」指整件事还是单个智能体的运行，但中英两边各自写对的概率远低于写错一边时露出的矛盾；
 *   3. 限定范围的词（scopedTerms）：「领队」/ Lead 只许出现在受控工作流相关的键里；
 *   4. 棘轮基线（scripts/naming/baseline.json）：记下替换开始前的全部命中（规则|文件|语言|键 → 命中词），
 *      门只拦基线之外的新命中，并要求把已经改好的条目从基线里删掉（基线只许变短）；本版网页部分的基线为空。
 * 泛指「操作」的英文 action（Actions 表头、High-risk actions…）不是产品名词，登记到 scripts/legacy-label-allow.json 的 terms 节：
 *   { "terms": { "<文案键或文件>": { "term": "<命中词>", "reason": "<理由>", "until": "vX.Y.Z" } } }
 * 每条豁免都须写明理由。当前版本达到 until 时失效；不能豁免整个文件。
 *
 * 用法：node scripts/check-legacy-labels.mjs [--json] [--root <含 src/ 的目录>] [--update-baseline]
 *   --root / --terms / --baseline / --allow / --version 只给自测用：把一份临时文案放进去，验证脚本确实会失败。
 */
import { readdirSync, readFileSync, statSync, existsSync, writeFileSync } from 'node:fs'
import { dirname, join, relative, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import ts from 'typescript'

const scriptDir = dirname(fileURLToPath(import.meta.url))
const rootArg = process.argv.indexOf('--root')
const webRoot = rootArg > 0 ? resolve(process.argv[rootArg + 1]) : join(scriptDir, '..')
const srcRoot = join(webRoot, 'src')
const srcRoots = [srcRoot, ...(rootArg < 0 && process.env.KITE_WEB_PRIVATE_ROOT) ? [join(process.env.KITE_WEB_PRIVATE_ROOT, 'src')] : []]
const argVal = (name) => {
  const i = process.argv.indexOf(name)
  return i > 0 ? process.argv[i + 1] : undefined
}
const repoRoot = join(scriptDir, '..', '..', '..')
const allowPath = resolve(argVal('--allow') ?? join(scriptDir, 'legacy-label-allow.json'))
const allow = existsSync(allowPath) ? JSON.parse(readFileSync(allowPath, 'utf8')) : {}
const termsPath = resolve(argVal('--terms') ?? join(repoRoot, 'scripts', 'naming', 'terms.json'))
const baselinePath = resolve(argVal('--baseline') ?? join(repoRoot, 'scripts', 'naming', 'baseline.json'))
const updateBaseline = process.argv.includes('--update-baseline')
const terms = JSON.parse(readFileSync(termsPath, 'utf8'))

/** 旧叫法：中文、英文各一条；英文按「当年的界面文案」收窄，免得误伤别处的同义短语（例如终端小贴士里的 Cross-machine calls）。 */
const RULES = [
  {
    id: 'category',
    zh: /代号行动\s*[/／|｜、]\s*会话|会话\s*[/／|｜、]\s*代号行动/,
    en: /\bcodenamed?\s*[/|]\s*sessions?\b|\bsessions?\s*[/|]\s*codenamed?\b/i,
    say: '行动列表不再按「代号行动 / 会话」分类',
  },
  { id: 'showTerminal', zh: /显示终端/, en: /\bshow terminals?\b/i, say: '行动列表上没有「显示终端」开关' },
  { id: 'crossCall', zh: /跨机呼叫/, en: /\bcross-machine call\b(?!s)/i, say: '「跨机呼叫」已并进「新建」，用 @机器 引用' },
  { id: 'controlOthers', zh: /控制其[它他]机器/, en: /\bcontrol other machines\b/i, say: '「控制其它机器」这个入口已不存在' },
  {
    id: 'shellEnv',
    zh: /KITE_DAEMON_ALLOW_SHELL/,
    en: /KITE_DAEMON_ALLOW_SHELL/,
    say: '界面文案里不放环境变量名；要用户执行的命令放进步骤块（util/osCommands.ts）',
  },
  { id: 'rce', zh: /\bRCE\b/, en: /\bRCE\b/, say: '「RCE」是安全圈黑话，用户看到的是「远程执行命令」' },
  {
    id: 'connector',
    // 在电脑上常驻的那个东西对用户就叫「云鸢」：一个概念一个叫法。英文的 connector 是同一个旧叫法的译名。
    zh: /接入程序/,
    en: /\bconnector\b/i,
    say: '在电脑上运行的那个东西对用户就叫「云鸢」（Kite），不叫「接入程序」/ connector',
  },
  {
    id: 'memberActivity',
    // 成员动态的浮钮与抽屉已经拿掉，界面上没有一个叫「成员动态」的地方可去（只剩「成员动态提醒」那一行设置）。
    zh: /(?:留在|仍在|还在|保留在|攒在|记在)成员动态/,
    en: /\b(?:stays?|still|kept|recorded)\s+in member activity\b/i,
    say: '不要写「动静留在成员动态里」：成员动态的入口已拿掉，指不到可见位置就说小，不指位置',
  },
  {
    id: 'daemon',
    // 前后不是字母数字下划线连字符：kite-daemon（程序名）、KiteDaemon（注册名）、whoDaemon（键名）放过；daemon.env（文件名）单独放过。
    // 句末的「daemon.」「daemons」命中。中英文界面都不出现，用户看到的是「云鸢」/ Kite。
    zh: /(?<![\w-])daemons?(?!\.env\b)(?![\w-])/i,
    en: /(?<![\w-])daemons?(?!\.env\b)(?![\w-])/i,
    say: '界面文案里不出现「daemon」，用户看到的是「云鸢」（Kite）；程序名 kite-daemon、文件名 daemon.env 可以',
  },
  {
    id: 'relay',
    // 模板里的 relay 多是标识符（value="relay"、data-testid），只查文案文件。
    zh: /(?<![\w-])relay(?![\w-])/i,
    en: /(?<![\w-])relay(?![\w-])/i,
    i18nOnly: true,
    say: '界面文案里不出现「relay」：用户不认这个名字，说「云鸢」（Kite）或直接说连上了；第三方中转站说「第三方网关」',
  },
]
/** 分类筛选用过的文案键：键本身存在就说明分类又回来了（值可以是任何话）。 */
const BANNED_KEYS = /^actionNav\.filter\.(?:codename|light|terminals)$/

function* walk(dir) {
  if (!existsSync(dir)) return
  for (const name of readdirSync(dir)) {
    if (name === 'node_modules' || name.startsWith('.')) continue
    const p = join(dir, name)
    if (statSync(p).isDirectory()) yield* walk(p)
    else yield p
  }
}
const isTest = (p) => /\.(test|spec)\.[tj]s$/.test(p) || /(^|\/)__tests__\//.test(p)

/** 去注释，行数保持不变（命中处的行号才对得上）。 */
function strip(text) {
  const blank = (m) => m.replace(/[^\n]/g, ' ')
  return text.replace(/<!--[\s\S]*?-->/g, blank).replace(/\/\*[\s\S]*?\*\//g, blank).replace(/(^|[^:'"`])\/\/.*$/gm, '$1')
}

const KEY_OF_LINE = /^\s*['"`]([\w.-]+)['"`]\s*:/
const hits = []
const note = (h) => hits.push(h)

for (const [source, file] of srcRoots.flatMap(source => [...walk(source)].map(file => [source, file]))) {
  const rel = relative(source, file)
  if (isTest(rel)) continue
  const isI18n = /^(?:i18n|content)\/[^/]+\.ts$/.test(rel)
  const isVue = rel.endsWith('.vue')
  if (!isI18n && !isVue) continue
  let text = strip(readFileSync(file, 'utf8'))
  if (isVue) {
    const from = text.search(/<template[\s>]/)
    const to = text.lastIndexOf('</template>')
    if (from < 0 || to < from) continue
    // 只保留 <template> 段，行数不变。
    const offset = text.slice(0, from).split('\n').length - 1
    text = '\n'.repeat(offset) + text.slice(from, to)
  }
  const lines = text.split('\n')
  lines.forEach((l, i) => {
    const key = isI18n ? KEY_OF_LINE.exec(l)?.[1] : undefined
    const excused = isI18n ? (key && allow.i18n?.[key]) : allow.vue?.[rel]
    if (excused) return
    if (key && BANNED_KEYS.test(key)) note({ file: rel, line: i + 1, rule: 'category', key, text: l.trim().slice(0, 120) })
    for (const r of RULES) {
      // i18nOnly：只查文案文件，模板里同名的多是标识符。
      if (r.i18nOnly && isVue) continue
      if (r.zh?.test(l) || r.en?.test(l)) note({ file: rel, line: i + 1, rule: r.id, key, text: l.trim().slice(0, 120) })
    }
  })
}

// ───────────────────────── 叫法术语表（terms.json）─────────────────────────
const escapeRe = (w) => w.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
const CJK = /[一-鿿]/
const retiredZh = (terms.retired?.zh ?? []).map((w) => ({ id: w, re: new RegExp(escapeRe(w)) }))
const retiredZhPat = (terms.retired?.zhPatterns ?? []).map((p) => ({ id: p, re: new RegExp(p) }))
const retiredEn = (terms.retired?.en ?? []).map((p) => ({ id: p, re: new RegExp(p, 'i') }))
const scoped = Object.entries(terms.scopedTerms ?? {}).map(([p, globs]) => ({
  id: p,
  re: new RegExp(p, CJK.test(p) ? '' : 'i'),
  globs: globs.map((g) => new RegExp(`^${g.split('*').map(escapeRe).join('.*')}$`)),
}))
const pairs = (terms.pairs ?? []).map((p) => ({
  zh: new RegExp(p.zh),
  zhNot: p.zhNot ? new RegExp(p.zhNot) : null,
  enNot: new RegExp(p.enNot, 'i'),
  say: p.say,
}))

/** 一段文字里命中的退役词：{ term: 词条, text: 原文里命中的那几个字 }；被更长的命中词包含的短词不重复报（「代号行动」不再算一次「行动」）。 */
function retiredIn(text0, lang) {
  // {action}、{lane} 这类占位符是代码里的名字，不是用户看到的字。
  const text = text0.replace(/\{[^{}]*\}/g, ' ')
  const found = []
  const add = (id, m) => found.push({ term: id, text: m[0] })
  if (lang === 'zh') {
    for (const { id, re } of retiredZh) {
      const m = re.exec(text)
      if (m) add(id, m)
    }
    // 「{n} 路」「几路」这类带数量的叫法：占位符本身就是数量，匹配要看原文。
    for (const { id, re } of retiredZhPat) {
      const m = re.exec(text0)
      if (m) add(id, m)
    }
  } else if (lang === 'en') {
    for (const { id, re } of retiredEn) {
      const m = re.exec(text)
      if (m) add(id, m)
    }
  }
  return found.filter((f) => !found.some((g) => g !== f && g.term.length > f.term.length && g.term.includes(f.term)))
}

/** i18n / content 里的每一条文案：文案键、语言、原文、行号。语言看字典变量名（xxxZh / xxxEn / zh / en）或键前缀 zh. / en.。 */
function entriesOf(file, rel) {
  const text = readFileSync(file, 'utf8')
  const sf = ts.createSourceFile(rel, text, ts.ScriptTarget.Latest, true)
  const out = []
  const nameOf = (n) => (ts.isIdentifier(n) || ts.isStringLiteral(n) || ts.isNoSubstitutionTemplateLiteral(n) ? n.text : undefined)
  const dictOf = (node) => {
    for (let p = node; p; p = p.parent) if (ts.isVariableDeclaration(p) && ts.isIdentifier(p.name)) return p.name.text
    return ''
  }
  const push = (node, path) => {
    const dict = dictOf(node)
    let key = path.join('.')
    let lang = null
    if (/(?:Zh|ZH)$/.test(dict) || dict === 'zh') lang = 'zh'
    else if (/(?:En|EN)$/.test(dict) || dict === 'en') lang = 'en'
    const m = /^(zh|en)\./.exec(key)
    if (m) {
      lang = m[1]
      key = key.slice(3)
    }
    if (!lang && CJK.test(node.text)) lang = 'zh'
    const base = dict === 'zh' || dict === 'en' ? 'D' : dict.replace(/(?:Zh|En|ZH|EN)$/, '')
    out.push({ rel, line: sf.getLineAndCharacterOfPosition(node.getStart(sf)).line + 1, group: `${rel}|${base}|${key}`, key, lang, text: node.text })
  }
  const isStr = (n) => ts.isStringLiteral(n) || ts.isNoSubstitutionTemplateLiteral(n)
  const visit = (node, path) => {
    if (ts.isPropertyAssignment(node)) {
      const k = nameOf(node.name)
      const np = k === undefined ? path : [...path, k]
      if (isStr(node.initializer)) push(node.initializer, np)
      else ts.forEachChild(node.initializer, (c) => visit(c, np))
      return
    }
    if (isStr(node) && node.parent && ts.isArrayLiteralExpression(node.parent)) {
      push(node, [...path, node.parent.elements.indexOf(node)])
      return
    }
    ts.forEachChild(node, (c) => visit(c, path))
  }
  visit(sf, [])
  return out
}

// 当前版本： 里最大的 vX.Y.Z（allow 条目的 until 与它比）。
function currentVersion() {
  const v = argVal('--version')
  if (v) return v
  const dir = join(repoRoot, 'docs', 'milestones')
  if (!existsSync(dir)) return 'v0.0'
  const all = readdirSync(dir).filter((n) => /^v\d+\.\d+\.\d+$/.test(n)).map((n) => n.slice(1).split('.').map(Number))
  all.sort((a, b) => a[0] - b[0] || a[1] - b[1] || a[2] - b[2])
  const top = all.at(-1)
  return top ? `v${top[0]}.${top[1]}` : 'v0.0'
}
const verKey = (v) => {
  const m = /^v?(\d+)\.(\d+)/.exec(v) ?? []
  return Number(m[1] ?? 0) * 100000 + Number(m[2] ?? 0)
}
const nowVersion = currentVersion()

/** 白名单 terms 节：{ "<文案键或文件>": { term, reason, until? } | [ … ] }。 */
const allowTerms = Object.entries(allow.terms ?? {}).flatMap(([where, v]) => (Array.isArray(v) ? v : [v]).map((e) => ({ where, ...e, used: false })))
for (const e of allowTerms) {
  if (!e.term || !e.reason || !String(e.reason).trim()) note({ file: e.where, line: 0, rule: 'allowInvalid', text: JSON.stringify(e) })
  else if (e.until && verKey(nowVersion) >= verKey(e.until)) note({ file: e.where, line: 0, rule: 'allowExpired', text: `${e.term} · 到期版本 ${e.until}，当前 ${nowVersion}：${e.reason}` })
}
const excusedBy = (where, rel, found) => {
  const e = allowTerms.find((a) => a.term && a.reason && (a.where === where || a.where === `${rel}:${where}` || a.where === rel) && (a.term === found.term || found.text.toLowerCase().includes(String(a.term).toLowerCase())))
  if (e) e.used = true
  return !!e
}

// 逐条检查 i18n / content。
const known = {} // 基线键 → 命中词，对照 baseline.json
const addKnown = (id, term) => (known[id] ||= []).includes(term) || known[id].push(term)
const groups = new Map()
for (const [source, file] of srcRoots.flatMap(source => [...walk(source)].map(file => [source, file]))) {
  const rel = relative(source, file)
  if (isTest(rel) || !/^(?:i18n|content)\/[^/]+\.ts$/.test(rel)) continue
  for (const e of entriesOf(file, rel)) {
    if (!groups.has(e.group)) groups.set(e.group, { rel, key: e.key, line: e.line, zh: null, en: null })
    const g = groups.get(e.group)
    if (e.lang) g[e.lang] = e
    if (!e.lang) continue
    // 1. 退役词
    for (const f of retiredIn(e.text, e.lang)) {
      if (excusedBy(e.key, rel, f)) continue
      addKnown(`retired|${rel}|${e.lang}|${e.key}`, f.term)
      note({ file: rel, line: e.line, rule: 'retired', key: e.key, lang: e.lang, term: f.term, text: e.text.slice(0, 120), baseId: `retired|${rel}|${e.lang}|${e.key}` })
    }
    // 3. 限定范围的词：「领队」/ Lead 只许出现在受控工作流相关的键里。
    for (const sc of scoped) {
      const m = sc.re.exec(e.text)
      if (!m || sc.globs.some((re) => re.test(e.key))) continue
      const f = { term: sc.id, text: m[0] }
      if (excusedBy(e.key, rel, f)) continue
      addKnown(`scoped|${rel}|${e.lang}|${e.key}`, sc.id)
      note({ file: rel, line: e.line, rule: 'scoped', key: e.key, lang: e.lang, term: sc.id, text: e.text.slice(0, 120), baseId: `scoped|${rel}|${e.lang}|${e.key}` })
    }
  }
}
// 2. 中英配对
for (const g of groups.values()) {
  if (!g.zh || !g.en) continue
  for (const p of pairs) {
    if (!p.zh.test(g.zh.text) || (p.zhNot && p.zhNot.test(g.zh.text))) continue
    const m = p.enNot.exec(g.en.text.replace(/\{[^{}]*\}/g, ' '))
    if (!m) continue
    const f = { term: p.enNot.source, text: m[0] }
    if (excusedBy(g.key, g.rel, f)) continue
    addKnown(`pair|${g.rel}|en|${g.key}`, f.term)
    note({ file: g.rel, line: g.en.line, rule: 'pair', key: g.key, lang: 'en', term: f.term, text: `${g.zh.text.slice(0, 60)} ⇄ ${g.en.text.slice(0, 60)}`, baseId: `pair|${g.rel}|en|${g.key}`, hint: p.say })
  }
}
// 模板里的字面量：只查中文的退役词，不进基线。
for (const [source, file] of srcRoots.flatMap(source => [...walk(source)].map(file => [source, file]))) {
  const rel = relative(source, file)
  if (isTest(rel) || !rel.endsWith('.vue')) continue
  let text = strip(readFileSync(file, 'utf8'))
  const from = text.search(/<template[\s>]/)
  const to = text.lastIndexOf('</template>')
  if (from < 0 || to < from) continue
  const offset = text.slice(0, from).split('\n').length - 1
  text = '\n'.repeat(offset) + text.slice(from, to)
  text.split('\n').forEach((l, i) => {
    if (allow.vue?.[rel]) return
    // 模板里的英文多是类名、文案键、组件名（class="ended-actions"、t('session.resume.action')），界面上的英文都走 i18n；这里只查中文。
    for (const f of retiredIn(l, 'zh')) {
      if (excusedBy(rel, rel, f)) continue
      note({ file: rel, line: i + 1, rule: 'retired', term: f.term, text: l.trim().slice(0, 120) })
    }
  })
}
for (const e of allowTerms) {
  if (e.term && e.reason && !e.used) note({ file: e.where, line: 0, rule: 'allowStale', text: `${e.term}：这条白名单已经没有对应的命中，请删掉（${e.reason}）` })
}

// 4. 棘轮基线：只拦基线之外的新命中；基线里已经改好的条目要删掉。
let baselineFile = existsSync(baselinePath) ? JSON.parse(readFileSync(baselinePath, 'utf8')) : {}
const baseline = baselineFile.web ?? {}
if (updateBaseline) {
  baselineFile = { ...baselineFile, web: Object.fromEntries(Object.entries(known).sort(([a], [b]) => (a < b ? -1 : 1))) }
  writeFileSync(baselinePath, JSON.stringify(baselineFile, null, 2) + '\n')
  console.log(`legacy-labels: 基线已更新，共 ${Object.keys(known).length} 条（见 ${relative(repoRoot, baselinePath)}）。`)
  process.exit(0)
}
const rest = []
for (const h of hits) {
  if (h.baseId && baseline[h.baseId]?.includes(h.term)) continue
  rest.push(h)
}
for (const [id, list] of Object.entries(baseline)) {
  for (const term of list) {
    if (!known[id]?.includes(term)) rest.push({ file: id.split('|')[1], line: 0, rule: 'baselineStale', key: id.split('|')[3], text: `${term}：基线里的这条已经改好，请从 baseline.json 删掉` })
  }
}
hits.length = 0
hits.push(...rest)

const hintOf = (h) => terms.hints?.[h.term] ?? ''
const SAY = {
  ...Object.fromEntries(RULES.map((r) => [r.id, r.say])),
  retired: (h) => `「${h.term}」是退役的叫法${hintOf(h) ? `，改说「${hintOf(h)}」` : ''}（对照表见 docs/conventions/naming.md）`,
  pair: (h) => h.hint ?? '中英文的叫法对不上',
  scoped: (h) => `「${h.term}」只许出现在受控工作流相关的键里（范围见 scripts/naming/terms.json 的 scopedTerms）`,
  baselineStale: () => '基线只许变短',
  allowInvalid: () => '白名单条目必须写 term 与 reason',
  allowExpired: () => '白名单条目已到期，请删掉对应的旧叫法',
  allowStale: () => '白名单条目没有对应的命中',
}
const say = (h) => (typeof SAY[h.rule] === 'function' ? SAY[h.rule](h) : SAY[h.rule])
if (process.argv.includes('--json')) {
  console.log(JSON.stringify({ hits }, null, 2))
} else if (hits.length) {
  for (const h of hits) console.error(`${h.file}:${h.line} [${h.rule}] ${say(h)}${h.key ? `（文案键 ${h.key}）` : ''}\n    ${h.text}`)
  console.error(`\n共 ${hits.length} 处旧叫法（规则见 scripts/check-legacy-labels.mjs 顶部；确有理由的登记到 scripts/legacy-label-allow.json 并写明理由）。`)
} else {
  console.log('legacy-labels: 界面文案与模板里没有旧叫法。')
}
process.exit(hits.length ? 1 : 0)
