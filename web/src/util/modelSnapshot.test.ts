import { afterEach, describe, expect, it } from 'vitest'
import { snapshotText } from './modelSnapshot'
import { agentModelLabel, modelDisplayName } from './modelLabel'
import { setLocale } from '../i18n'

afterEach(() => setLocale('zh'))

describe('模型 · 深度快照文案', () => {
  it('只读 runtimeOptions：已知值显示「模型 · 深度」', () => {
    // 显示名只来自后台给的名字表；没有表就原样显示取值，不按型号猜。
    const s = snapshotText({ runtimeOptions: { model: 'claude-opus-5-5', effort: 'high' } }, { 'claude-opus-5-5': 'Opus 5.5' })
    expect(s.modelUnknown).toBe(false)
    expect(s.label).toBe('Opus 5.5 · 高')
    expect(snapshotText({ runtimeOptions: { model: 'claude-opus-5-5', effort: 'high' } }).label).toBe('claude-opus-5-5 · 高')
    // 会话自己带的显示名（创建时后台写下的）优先于名字表。
    expect(snapshotText({ runtimeOptions: { model: 'claude-opus-5-5', modelLabel: 'Opus 5.5 (1M)', effort: 'high' } }, { 'claude-opus-5-5': 'Opus 5.5' }).label).toBe('Opus 5.5 (1M) · 高')
    expect(s.label).toContain(' · ')
    // 悬停只写显示名，不露原样取值。
    expect(s.title.split('\n')[0]).toBe('Opus 5.5')
    expect(s.title).not.toContain('claude-opus-5-5')
    // Codex 目录里的五个取值（terra 不再带空格、不再被截成 gpt-6.1）：显示名就是取值本身，五个两两可区分，悬停里也是显示名。
    const codex = ['gpt-6.1-sol', 'gpt-6.1-sol-mini', 'gpt-6.1-terra', 'gpt-6-luna', 'gpt-6-astra']
    expect(codex.map((m) => modelDisplayName(m))).toEqual(codex)
    expect(new Set(codex.map((m) => snapshotText({ runtimeOptions: { model: m, effort: 'low' } }).label)).size).toBe(5)
    const terra = snapshotText({ runtimeOptions: { model: 'gpt-6.1-terra', effort: 'low' } })
    expect(terra.label).toBe('gpt-6.1-terra · 低')
    expect(terra.title).toContain('gpt-6.1-terra')
  })

  it('DeepSeek 的 JSON 对取值：标签只显示模型那一段；有清单名字时优先用清单；悬停里才有原样取值', () => {
    const raw = '["deepseek-official","deepseek-flash"]'
    const named = { [raw]: 'DeepSeek-V4.1-Flash' }
    // 没有清单：认 [服务商, 模型] 两段字符串，只留模型段。
    expect(modelDisplayName(raw)).toBe('deepseek-flash')
    expect(modelDisplayName(` ${raw} `)).toBe('deepseek-flash')
    expect(agentModelLabel(raw, 'max')).toBe('deepseek-flash · 最高')
    // 解析不了 / 不是恰好两段字符串：照旧原样返回。
    for (const bad of ['["deepseek-official"', '["a"]', '["a","b","c"]', '["a",1]', '["a",""]', '[]', '{"a":"b"}']) expect(modelDisplayName(bad)).toBe(bad)
    // 既有写法不受影响（1M 后缀、服务商前缀）；不再按型号猜产品名。
    expect(modelDisplayName('gpt-6.1-sol[1m]')).toBe('gpt-6.1-sol 1M')
    expect(modelDisplayName('opus[1m]')).toBe('opus 1M')
    expect(modelDisplayName('deepseek/deepseek-v4.1')).toBe('deepseek-v4.1')
    // 有清单：优先清单里的名字；清单没这一项退回通用写法。
    expect(modelDisplayName(raw, named)).toBe('DeepSeek-V4.1-Flash')
    expect(modelDisplayName(raw, { other: 'x' })).toBe('deepseek-flash')
    expect(agentModelLabel(raw, 'max', named)).toBe('DeepSeek-V4.1-Flash · 最高')
    // 对话页模型标签与悬停：界面上不出现方括号与引号，原样取值哪里都不露。
    const snap = snapshotText({ runtimeOptions: { model: raw, effort: 'max' } }, named)
    expect(snap.label).toBe('DeepSeek-V4.1-Flash · 最高')
    expect(snap.label).not.toMatch(/[\[\]"]/)
    expect(snap.title.split('\n')[0]).toBe('DeepSeek-V4.1-Flash')
    expect(snap.title).not.toContain(raw)
    expect(snapshotText({ runtimeOptions: { model: raw, effort: 'max' } }).label).toBe('deepseek-flash · 最高')
  })

  it('模型读不到：写「模型未知」而不是留空，悬停带原因', () => {
    const s = snapshotText({ runtimeOptions: { model: '', effort: 'high', modelUnknown: 'evidence_pending' } })
    expect(s.modelUnknown).toBe(true)
    expect(s.label.startsWith('模型未知')).toBe(true)
    expect(s.title).toContain('等它开始回答')
  })

  it('完全没有快照：模型未知，深度不凭空冒出「深度未知」', () => {
    const s = snapshotText({})
    expect(s.label).toBe('模型未知')
    expect(s.effortUnknown).toBe(false)
  })

  it('深度只在 relay 明说读不到时才写「深度未知」；不认识的原因码当没说', () => {
    expect(snapshotText({ runtimeOptions: { model: 'claude-opus-5-5', effort: '', effortUnknown: 'evidence_unavailable' } }).label).toContain('深度未知')
    expect(snapshotText({ runtimeOptions: { model: 'claude-opus-5-5', effort: '', effortUnknown: 'something_new' as never } }).label).not.toContain('深度未知')
  })

  it('不拿 session.model / session.effort 兜底（快照之外的字段一概不读）', () => {
    const s = snapshotText({ runtimeOptions: undefined, model: 'claude-opus-5-5', effort: 'max' } as never)
    expect(s.modelUnknown).toBe(true)
    expect(s.label).not.toContain('Opus')
  })

  it('英文界面不混中文', () => {
    setLocale('en')
    const s = snapshotText({ runtimeOptions: { model: '', effort: '', modelUnknown: 'evidence_pending' } })
    expect(/[\u4e00-\u9fff]/.test(s.label + s.title)).toBe(false)
  })
})

describe('按项显示：每个原因码都有自己的话（模型、深度各一份）', () => {
  const REASONS = ['evidence_pending', 'evidence_unavailable', 'managed_settings', 'alias_unresolved', 'alias_pending', 'env_override'] as const
  it.each(['zh', 'en'] as const)('%s：模型未知与深度未知各带原因，不露码、不写「默认」、不留空', (lang) => {
    setLocale(lang)
    const generic = snapshotText({ runtimeOptions: { model: '', effort: '' } }).title
    const seenModel = new Set<string>()
    for (const code of REASONS) {
      const m = snapshotText({ runtimeOptions: { model: '', effort: 'high', modelUnknown: code } })
      expect(m.label.trim(), code).not.toBe('')
      expect(m.title, code).not.toContain(code)
      expect(m.title, code).not.toBe(generic)
      if (lang === 'en') expect(m.title + m.label, code).not.toMatch(/[\u4e00-\u9fff]/)
      seenModel.add(m.title.split('\n')[0]!)
      const e = snapshotText({ runtimeOptions: { model: 'claude-opus-5-5', effort: '', effortUnknown: code } })
      expect(e.effortUnknown, code).toBe(true)
      expect(e.label, code).toContain(lang === 'zh' ? '深度未知' : 'Effort unknown')
      expect(e.title, code).not.toContain(code)
      expect(e.title.split('\n')[1] ?? '', code).not.toBe('')
      if (lang === 'en') expect(e.title + e.label, code).not.toMatch(/[\u4e00-\u9fff]/)
    }
    // 别名那一类允许两个码共用一句，其余各说各的：至少 5 种不同的话。
    expect(seenModel.size).toBeGreaterThanOrEqual(5)
  })
})

describe('按项状态（relay 的 modelState / effortState + 原因）', () => {
  it('读 modelReason / effortReason 的原因；模型已知、深度未知互不影响', () => {
    const s = snapshotText({ runtimeOptions: { model: 'claude-opus-5-5', effort: '', modelState: 'known', effortState: 'unknown', effortReason: 'evidence_unavailable' } }, { 'claude-opus-5-5': 'Opus 5.5' })
    expect(s.modelUnknown).toBe(false)
    expect(s.effortUnknown).toBe(true)
    expect(s.label).toContain('Opus')
    expect(s.label).toContain('深度未知')
    expect(s.title).toContain('这个智能体不告诉我们它用的深度')
  })

  it('模型未知、深度已知：各写各的，页头不空', () => {
    const s = snapshotText({ runtimeOptions: { model: '', effort: 'high', modelState: 'unknown', effortState: 'known', modelReason: 'alias_pending' } })
    expect(s.modelUnknown).toBe(true)
    expect(s.effortUnknown).toBe(false)
    expect(s.label.startsWith('模型未知 · ')).toBe(true)
    expect(s.title).toContain('只知道是哪一系列')
  })

  it('深度有取值但来自这台电脑上的环境设置（effortReason=env_override）：取值照常显示，并说明来源', () => {
    const s = snapshotText({ runtimeOptions: { model: 'claude-opus-5-5', effort: 'high', modelState: 'known', effortState: 'known', effortReason: 'env_override' } })
    expect(s.effortUnknown).toBe(false)
    expect(s.title).toContain('这个深度由这台电脑上的设置指定')
    const plain = snapshotText({ runtimeOptions: { model: 'claude-opus-5-5', effort: 'high', modelState: 'known', effortState: 'known' } })
    expect(plain.title).not.toContain('这台电脑上的设置')
  })

  it('effortState=unknown 但没给原因码：写「深度未知」加兜底原因，不留空、不露码', () => {
    const s = snapshotText({ runtimeOptions: { model: 'claude-opus-5-5', effort: '', modelState: 'known', effortState: 'unknown' } })
    expect(s.label).toContain('深度未知')
    expect(s.title.split('\n')[1]).toContain('暂时读不到')
  })
})
