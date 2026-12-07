// 守则的 mock（只在 dev 的 mock 分支被调用）：内存里一份。?mockRules=empty 没有守则；full 在用刚好 20 条；over 在用 22 条
// （超过上限）；不带参数是一份常见的示例（有久未用上的提示行，已退役的有几条）。
// 校验只做到够界面走通：版本冲突、满 20 条、相近守则。
import { config } from './config'
import { locale } from '../i18n'
import { RulesError, type RuleFields, type RuleList, type RuleSourceChoice, type RuleView } from './rules'

const DAY = 86_400_000
const ago = (days: number) => new Date(Date.now() - days * DAY).toISOString()

// i18n-allow-block: 示例账号的用户数据（守则原句、会话代号），只在 dev 的 mock 分支存在
const LINES: { line: string; scenes: string[]; detail?: string }[] = [
  { line: '功能 PR 只跑自动轻量 CI，不手动触发全量', scenes: ['merge_ci'] },
  { line: '换方案时在同一个 PR 里删净旧代码、测试、文案键与模拟数据', scenes: ['member'], detail: '删到 grep 不出旧名字为止；留着没人用的东西，下一个人会当成还在用。' },
  { line: '界面改动先起本地调试页给用户过目，再交付', scenes: ['ui_copy'] },
  { line: '产品文案只写用户能感知的事实，不写研发进度', scenes: ['ui_copy', 'release'] },
  { line: '派活前先读最新的任务单版本，别凭记忆', scenes: ['host', 'dispatch'] },
  { line: '发布前核对线上版本与候选版本是同一条线', scenes: ['release'] },
  { line: '调研类的活只读不写，结论写进档案', scenes: ['design'] },
  { line: '推送前跑一遍文档门，改了 docs 下任何文件都要跑', scenes: ['merge_ci', 'member'] },
  { line: '接手会话先看续接包，再动手', scenes: ['host'] },
  { line: '测试用例走真实入口，不绕开它要验的那条路', scenes: ['member'] },
  { line: '评审意见逐条回复：已按 / 偏离及原因', scenes: ['dispatch', 'member'] },
  { line: '一次性的验证容器跑完就停掉并删除', scenes: ['member'] },
  { line: '截图不进仓库，放行动档案', scenes: ['ui_copy', 'member'] },
  { line: '合并前以推送后 CI 全绿为准，本地门不能顶替', scenes: ['merge_ci'] },
  { line: '改完先在本机跑类型检查', scenes: ['ui_copy', 'merge_ci'] },
  { line: '生产只读，不在生产上试', scenes: ['release', 'member'] },
  { line: '一个产品只设一个负责人，不交叠', scenes: ['dispatch'] },
  { line: '遇到未明确的需求，先向主持确认', scenes: ['member'] },
  { line: '密钥走密钥保管应用，不贴进对话与命令行', scenes: ['member'] },
  { line: '用户的决定与解释权最后算数', scenes: ['host'] },
  { line: '失败的门先做对照实验，再判归属', scenes: ['merge_ci'] },
  { line: '写完交付物再自查一遍字数与口径', scenes: ['design'] },
]
const EN_LINES: { line: string; detail?: string }[] = [
  { line: 'Feature PRs run only the light CI automatically; never trigger the full run by hand' },
  { line: 'When replacing an approach, delete the old code, tests, copy keys and mock data in the same PR', detail: 'Delete until grep finds no old names; leftovers that nobody uses get mistaken for live code by the next person.' },
  { line: 'Start a local preview and let the user look before delivering UI changes' },
  { line: 'Product copy states only what users can perceive, never development progress' },
  { line: 'Before dispatching, read the latest version of the task brief instead of relying on memory' },
  { line: 'Before release, check that the live version and the candidate are on the same line' },
  { line: 'Research tasks are read-only; write conclusions into the archive' },
  { line: 'Run the docs gate before pushing whenever anything under docs changed' },
  { line: 'When taking over a session, read the resume pack first' },
  { line: 'Tests go through the real entry point and do not bypass the path under test' },
  { line: 'Reply to each review comment: followed / deviated and why' },
  { line: 'Stop and delete throwaway verification containers once the run is done' },
  { line: 'Screenshots stay out of the repo; put them in the action archive' },
  { line: 'Before merging, rely on a fully green CI after the push, not the local gate' },
  { line: 'Run the type check locally after each change' },
  { line: 'Production is read-only; never experiment there' },
  { line: 'One owner per product, with no overlap' },
  { line: 'Check unclear requirements with the host' },
  { line: 'Secrets go through the vault; never paste them into chat or command lines' },
  { line: "The user's decision and interpretation have the final say" },
  { line: 'For a failing gate, run a control experiment before deciding who owns it' },
  { line: 'After writing a deliverable, recheck word count and wording once' },
]
const EN_SOURCES = ['Merge', 'Link', 'Cleanup']
const EN_EXTRA = 'Wrap-up'
const SOURCES: RuleSourceChoice[] = [
  { id: 'tk_mock_a', codename: '汇流', endedAt: ago(2) },
  { id: 'tk_mock_b', codename: '牵线', endedAt: ago(5) },
  { id: 'tk_mock_c', codename: '清库', endedAt: ago(9) },
]
// i18n-allow-block-end

// i18n-allow-block: 示例守则的出处标签，只在 dev 的 mock 分支存在
const isEn = () => locale.value === 'en'
function make(i: number, partial: Partial<RuleView> = {}): RuleView {
  const base = LINES[i % LINES.length]
  const l = isEn() ? { ...base, ...EN_LINES[i % EN_LINES.length] } : base
  const name = (k: number) => (isEn() ? EN_SOURCES[k % 3] : SOURCES[k % 3].codename)
  return {
    id: `r_mock_${i}`,
    seq: i + 1,
    oneLine: l.line,
    detail: l.detail,
    scenes: l.scenes,
    sources: [{ kind: 'action', id: SOURCES[i % 3].id, label: name(i) }, ...(i % 4 === 0 ? [{ kind: 'action' as const, id: SOURCES[(i + 1) % 3].id, label: name(i + 1) }, { kind: 'action' as const, id: 'tk_mock_d', label: isEn() ? EN_EXTRA : '收口' }] : [])],
    state: 'active',
    status: 'in_use',
    version: 1,
    createdAt: ago(30 - i),
    updatedAt: ago(20 - (i % 10)),
    lastInjected: i % 5 === 3 ? undefined : { actionId: SOURCES[i % 3].id, codename: name(i), at: ago(1 + (i % 6)) },
    ...partial,
  }
}

function seed(): RuleView[] {
  const mode = config.mockRules
  if (mode === 'empty') return []
  if (mode === 'full' || mode === 'over') {
    const n = mode === 'full' ? 20 : 22
    return Array.from({ length: n }, (_, i) => make(i))
  }
  return [
    make(0),
    make(1),
    make(2),
    make(3),
    make(4, { flags: [{ flag: 'retire_candidate', idleStreak: 5 }], lastInjected: undefined }),
    make(5),
    make(6),
    make(9, { state: 'retired', status: 'retired', mergedInto: 'r_mock_1', retiredReason: 'merged' }),
    make(10, { state: 'retired', status: 'retired', retiredReason: 'unused' }),
  ]
}
// i18n-allow-block-end

let rules: RuleView[] = seed()
let revision = 1
let nextSeq = rules.length + 1
const sleep = () => new Promise<void>((r) => setTimeout(r, 120))

function counts(): Pick<RuleList, 'inUse' | 'retired' | 'limit'> {
  return {
    inUse: rules.filter((r) => r.state === 'active' && r.status === 'in_use').length,
    retired: rules.filter((r) => r.state === 'retired').length,
    limit: 20,
  }
}

function find(id: string, version: number): RuleView {
  const r = rules.find((x) => x.id === id)
  if (!r) throw new RulesError('rule_not_found')
  if (r.version !== version) throw new RulesError('rule_version_conflict', '', r.version)
  return r
}

function bump(r: RuleView) {
  r.version += 1
  r.updatedAt = new Date().toISOString()
  revision += 1
}

function bigrams(s: string): Set<string> {
  const out = new Set<string>()
  const t = s.replace(/\s+/g, '')
  for (let i = 0; i + 1 < t.length; i++) out.add(t.slice(i, i + 2))
  return out
}

function similar(a: string, b: string): number {
  const x = bigrams(a)
  const y = bigrams(b)
  let shared = 0
  for (const g of x) if (y.has(g)) shared++
  return shared / Math.max(1, Math.min(x.size, y.size))
}

function checkFields(f: RuleFields, existing?: RuleView) {
  const line = (f.oneLine ?? existing?.oneLine ?? '').trim()
  if (!line) throw new RulesError('rule_line_required', 'oneLine')
  if ([...line].length > 60) throw new RulesError('rule_line_too_long', 'oneLine')
  const scenes = f.scenes ?? existing?.scenes ?? []
  if (scenes.length === 0) throw new RulesError('rule_scene_required', 'scenes')
  if (scenes.length > 3) throw new RulesError('rule_scene_invalid', 'scenes')
  if ((f.sources ?? existing?.sources ?? []).length === 0) throw new RulesError('rule_source_required', 'sources')
}

function conflicts(line: string, scenes: string[], skip: string[], distinct: string[]) {
  return rules
    .filter((r) => r.state === 'active' && !skip.includes(r.id) && !distinct.includes(r.id) && r.scenes.some((s) => scenes.includes(s)))
    .map((r) => ({ id: r.id, seq: r.seq, oneLine: r.oneLine, scenes: r.scenes, similarity: similar(line, r.oneLine) }))
    .filter((c) => c.similarity >= 0.3)
}

export const mockRules = {
  async list(): Promise<RuleList> {
    await sleep()
    return { rules: rules.map((r) => ({ ...r })), ...counts(), revision }
  },
  async create(f: RuleFields): Promise<void> {
    await sleep()
    checkFields(f)
    if (counts().inUse >= 20) throw new RulesError('rule_limit_reached')
    const distinct = (f.distinctFrom ?? []).map((d) => d.ruleId)
    const hit = conflicts(f.oneLine ?? '', f.scenes ?? [], [], distinct)
    if (hit.length > 0) throw new RulesError('rule_conflict', '', undefined, hit)
    const now = new Date().toISOString()
    rules.push({
      id: `r_mock_new_${nextSeq}`, seq: nextSeq++, oneLine: (f.oneLine ?? '').trim(), detail: f.detail?.trim() || undefined, scenes: f.scenes ?? [],
      sources: (f.sources ?? []).map((s) => ({ ...s })), state: 'active', status: 'in_use', version: 1, createdAt: now, updatedAt: now,
    })
    revision += 1
  },
  async update(id: string, version: number, f: RuleFields): Promise<void> {
    await sleep()
    const r = find(id, version)
    checkFields(f, r)
    const distinct = (f.distinctFrom ?? []).map((d) => d.ruleId)
    const line = f.oneLine ?? r.oneLine
    const hit = f.oneLine !== undefined || f.scenes !== undefined ? conflicts(line, f.scenes ?? r.scenes, [id], distinct) : []
    if (hit.length > 0) throw new RulesError('rule_conflict', '', undefined, hit)
    if (f.oneLine !== undefined) r.oneLine = f.oneLine.trim()
    if (f.detail !== undefined) r.detail = f.detail.trim() || undefined
    if (f.scenes) r.scenes = f.scenes
    if (f.sources) r.sources = f.sources.map((s) => ({ ...s }))
    bump(r)
  },
  async merge(ids: string[], versions: Record<string, number>, f: RuleFields): Promise<void> {
    await sleep()
    const rs = ids.map((id) => find(id, versions[id]))
    const [head, ...rest] = rs
    head.oneLine = (f.oneLine ?? head.oneLine).trim()
    head.scenes = f.scenes ?? [...new Set(rs.flatMap((r) => r.scenes))].slice(0, 3)
    head.sources = [...new Map(rs.flatMap((r) => r.sources).map((s) => [`${s.kind}:${s.id}`, s])).values()]
    bump(head)
    for (const r of rest) {
      r.state = 'retired'
      r.status = 'retired'
      r.mergedInto = head.id
      bump(r)
    }
  },
  async retire(id: string, version: number): Promise<void> {
    await sleep()
    const r = find(id, version)
    r.state = 'retired'
    r.status = 'retired'
    r.retiredReason = 'retired'
    bump(r)
  },
  async restore(id: string, version: number): Promise<void> {
    await sleep()
    const r = find(id, version)
    if (counts().inUse >= 20) throw new RulesError('rule_limit_reached')
    r.state = 'active'
    r.status = 'in_use'
    r.mergedInto = undefined
    r.retiredReason = undefined
    bump(r)
  },
  async sources(): Promise<RuleSourceChoice[]> {
    await sleep()
    return SOURCES.map((s, k) => ({ ...s, codename: isEn() ? EN_SOURCES[k] : s.codename }))
  },
}
