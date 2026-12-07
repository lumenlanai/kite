import { readFileSync } from 'node:fs'
import { resolve } from 'node:path'
import { afterEach, beforeEach, describe, expect, it } from 'vitest'
import { locale, registerMessages, setLocale, t } from './index'
import { messages } from './messages'
import { resumeFailureNotice, upgradeWaitingNotice } from '../util/resumeFailureNotice'

beforeEach(() => {
  localStorage.clear()
  setLocale('zh')
})
afterEach(() => setLocale('zh'))

describe('i18n', () => {
  it('默认 zh，setLocale 切到 en 后 t() 返回英文', () => {
    expect(t('topbar.tab.actions')).toBe('会话')
    setLocale('en')
    expect(locale.value).toBe('en')
    expect(t('topbar.tab.actions')).toBe('Sessions')
  })

  it('{n} 插值（数字 / 字符串都行）', () => {
    expect(t('topbar.online', { n: 3 })).toBe('3 台在线')
    setLocale('en')
    expect(t('topbar.online', { n: 3 })).toBe('3 online')
  })

  it('setLocale 持久化到 localStorage 并同步 <html lang>', () => {
    setLocale('en')
    expect(localStorage.getItem('kite.lang')).toBe('en')
    expect(document.documentElement.lang).toBe('en')
  })

  it('缺失 key 回落 key 本身（暴露漏翻）', () => {
    // @ts-expect-error 故意传不存在的 key
    expect(t('nope.missing')).toBe('nope.missing')
  })

  it('zh 与 en 字典 key 集合完全一致（无漏翻 / 无多余）', async () => {
    const { messages } = await import('./messages')
    const zhKeys = Object.keys(messages.zh).sort()
    const enKeys = Object.keys(messages.en).sort()
    expect(enKeys).toEqual(zhKeys)
    // 文案里说到已登记应用只写 {app.<码或角色>}（句中）、{appStart.…}（句首）、{appName.…}（登记名）：
    // 每个这样的占位都要能从已登记应用的数据里取到中英两个名字，英文名里不混中文；应用名本身不进通用表（下面那条「不点名」的门管这个）。
    const { registeredAppName } = await import('./ecoApps')
    const forms = { app: 'inline', appStart: 'start', appName: 'name' } as const
    const tokens = new Set<string>()
    for (const dict of [messages.zh, messages.en]) {
      for (const v of Object.values(dict as Record<string, string>)) for (const m of v.matchAll(/\{(app|appStart|appName)\.([\w.-]+)\}/g)) tokens.add(`${m[1]}:${m[2]}`)
    }
    expect(tokens.size).toBeGreaterThan(0)
    const nameOf = (token: string, lang: 'zh' | 'en') => registeredAppName(token.split(':')[1], lang, forms[token.split(':')[0] as keyof typeof forms])
    expect([...tokens].filter((k) => !nameOf(k, 'zh') || !nameOf(k, 'en'))).toEqual([])
    expect([...tokens].filter((k) => /[一-鿿]/.test(nameOf(k, 'en')))).toEqual([])
    // 冻结期手动升级与「有成员在等主持」的文案：中英都有、英文不混中文、不露内部词。
    const added = ['dev.update.badge.held', 'dev.update.act.latest', 'dev.update.held.note', 'dev.update.held.busy', 'dev.update.held.busy.one', 'dev.update.held.idle', 'dev.update.held.idle.one', 'memberWaiting.title', 'memberWaiting.body.submission', 'memberWaiting.body.needsInput'] as const
    for (const key of added) {
      expect(messages.zh[key], `zh 缺 ${key}`).toBeTruthy()
      expect(/[一-鿿]/.test(messages.en[key]), `${key} 的英文里混了中文`).toBe(false)
      expect(/noticeKind|updateHeld|member_waiting|submission\.|needs_input/.test(messages.zh[key] + messages.en[key]), `${key} 露了内部词`).toBe(false)
    }
  })

  it('编码工具区的文案中英键集合相等，每个原因码都有话', () => {
    const keys = (loc: 'zh' | 'en') => Object.keys(messages[loc]).filter((k) => k.startsWith('install.')).sort()
    expect(keys('en')).toEqual(keys('zh'))
    expect(keys('zh')).toHaveLength(42)
    for (const code of ['permission_denied', 'runtime_unavailable', 'lock_mismatch', 'platform_unsupported', 'daemon_upgrade', 'download_failed', 'disk_space', 'integrity_mismatch', 'self_check_failed', 'blocked_by_security']) {
      for (const loc of ['zh', 'en'] as const) {
        const text = (messages[loc] as Record<string, string>)[`install.reason.${code}`]
        expect(text, `${loc} ${code}`).toBeTruthy()
        expect(text).not.toContain(code)
      }
    }
    const en = Object.entries(messages.en).filter(([k]) => k.startsWith('install.'))
    expect(en.map(([, v]) => v).join('')).not.toMatch(/[一-鿿]/)
  })

  // 委托派发退役：设置里不再有这一页，也没有它的键；旧深链 ?settings=orchestrator 按未知 tab 处理。
  it('设置不再有委托派发', async () => {
    const { isSettingsTab } = await import('../stores/settingsUi')
    expect(isSettingsTab('orchestrator')).toBe(false)
    for (const loc of ['zh', 'en'] as const) {
      const keys = Object.keys(messages[loc])
      expect(keys.filter((k) => k === 'settings.tab.orchestrator' || k.startsWith('settings.orchestrator.'))).toEqual([])
    }
  })

  // 语言与决策卡选项在中英两种语言中齐备，共用选项复用已有键。
  it('语言设置、决策卡选项与错误提示的文案逐字一致', async () => {
    const { messages } = await import('./messages')
    const { choiceLabel } = await import('../util/decisionChoices')
    const want: Record<string, [string, string]> = {
      'decision.choice.force_end.keep_open': ['先不结束', 'Not yet'],
      'decision.choice.force_end.force': ['强制结束', 'End anyway'],
      'decision.choice.criterion_drop.keep': ['继续保留', 'Keep it'],
      'decision.choice.criterion_drop.drop': ['放弃这条', 'Drop it'],
      'decision.choice.intake.decline': ['这次不做', 'Skip this time'],
      'decision.choice.intake.continue': ['继续安排', 'Keep it planned'],
      'dossierUsage.expandConfirm': ['加大到 {next}？加大后会多占用你账号的存储空间。', 'Enlarge to {next}? This will use more of your account storage.'],
      'settings.language.title': ['语言', 'Language'],
      'settings.language.note': ['智能体写给你看的内容也会用这个语言，从新开的对话开始生效。', 'Agents will write what you read in this language too, starting with new conversations.'],
      'settings.language.err.invalid': ['不支持这个语言，请从列表里选择。', "That language isn't available. Choose one from the list."],
      'decision.err.choiceInvalid': ['这张卡只能从给出的选项里选一个。', 'Pick one of the options on this card.'],
    }
    for (const [key, [zh, en]] of Object.entries(want)) {
      expect((messages.zh as Record<string, string>)[key], `zh ${key}`).toBe(zh)
      expect((messages.en as Record<string, string>)[key], `en ${key}`).toBe(en)
      expect(/[一-鿿]/.test(en), `${key} 的英文里混了中文`).toBe(false)
    }
    // 加大会话档案的新文案：每一条中英都有、且不是同一句。
    for (const k of Object.keys(messages.zh).filter((k) => /^(dossierExpand|dossierUsage|decision\.choice\.dossier_expand)\./.test(k))) expect((messages.en as Record<string, string>)[k], k).not.toBe((messages.zh as Record<string, string>)[k])
    expect(choiceLabel('approval.approve')).toBe('decision.approval.approve')
    expect(choiceLabel('criteria_change.reject')).toBe('decision.criteria.disagree')
    expect(choiceLabel('future.code')).toBeNull()
  })

  // 「在支持的应用的设置页」两个「的」连用，读着像机翻。
  it('连接页空态读着顺，不出现连用的「的」', async () => {
    const { messages } = await import('./messages')
    expect(messages.zh['connections.emptyHint']).toBe('在支持的应用里打开设置页，点「连接云鸢」即可。')
    for (const [key, value] of Object.entries(messages.zh)) {
      expect(/的[^，。；、！？「」]{0,4}的[^，。；、！？「」]{0,2}(设置页|页面)/.test(value), `${key}：${value}`).toBe(false)
    }
  })

  // ── 行动外壳换形态时新增/退役的文案──
  it('新建行动与左栏两组的文案中英成对，且不泄漏内部词', async () => {
    const { messages } = await import('./messages')
    const added = [
      'actionCenter.newSession',
      'actionCenter.groupCurrent',
      'actionCenter.groupHistory',
      'actionCenter.dot.waiting',
      'actionCenter.dot.running',
      'actionCenter.dot.done',
      'actionCenter.dot.failed',
      'actionCenter.dot.cancelled',
      'actionCenter.stopAction',
    ] as const
    for (const key of added) {
      expect(messages.zh[key], `zh 缺 ${key}`).toBeTruthy()
      expect(messages.en[key], `en 缺 ${key}`).toBeTruthy()
      // 英文侧不冒中文，中文侧不留英文占位。
      expect(/[一-鿿]/.test(messages.en[key]), `${key} 的英文里混了中文`).toBe(false)
    }
    // 内部词一个都不许出现在用户看得到的文案里。
    const leaks = [/\bhandling\b/i, /\bmanaged\b/i, /\bdirect\b/i, /\brespond\b/i, /\broute\b/i, /\bintake\b/i, /\bheadless\b/i]
    for (const key of added) {
      for (const dict of [messages.zh, messages.en]) {
        for (const leak of leaks) {
          expect(leak.test(dict[key]), `${key} 泄漏内部词：${dict[key]}`).toBe(false)
        }
      }
    }
    // 退役的四组组名与那句分诊介绍语不再存在（它们把一件事说成三种形态）。
    for (const gone of ['actionCenter.createIntro', 'actionCenter.groupWaiting', 'actionCenter.groupActive', 'actionCenter.groupPaused', 'actionCenter.groupDone', 'actionCenter.createWorkspace']) {
      expect(Object.keys(messages.zh)).not.toContain(gone)
      expect(Object.keys(messages.en)).not.toContain(gone)
    }
  })

  // 界面文案不点名任何生态产品：开源版（核心）里看不到产品名，云版由插件把名字换回去。
  // 产品名规则读 scripts/guards/oss-tidy.json 的 eco-name（与 G-OS3 同一条）；它的 (?i:…) 分组 Node 22 建不出来，拆成两条正则：任一命中即算命中。
  it('界面文案不点名单一生态产品', async () => {
    const { messages } = await import('./messages')
    const { tableText, tableTextKeys } = await import('./tableText')
    const ecoName = (JSON.parse(readFileSync(resolve(process.cwd(), '../scripts/guards/oss-tidy.json'), 'utf8')) as { rules: { 'eco-name': string } }).rules['eco-name']
    const folded = /\(\?i:([^)]*)\)\|?/.exec(ecoName)![1]
    const named = [new RegExp(ecoName.replace(/\(\?i:[^)]*\)\|?/, '')), new RegExp(folded, 'i')]
    const values: [string, string][] = []
    for (const [lang, dict] of Object.entries(messages)) for (const [key, value] of Object.entries(dict as Record<string, string>)) values.push([`${lang}.${key}`, value])
    for (const key of tableTextKeys()) for (const lang of ['zh', 'en'] as const) values.push([`${lang}.${key}`, tableText(key, lang) ?? ''])
    expect(values.length).toBeGreaterThan(Object.keys(messages.zh).length * 2)
    for (const [where, value] of values) {
      for (const pattern of named) expect(pattern.test(value), `${where} 点名了生态产品：${value}`).toBe(false)
    }
  })

  it('版本插件的 table.* 词条写进独立词表，路径不存在当场报错', async () => {
    const { agentKeyWords } = await import('./agentKey')
    const { registeredAppName } = await import('./ecoApps')
    const { dsrErrorMessages } = await import('./dsrErrors')
    const { tableText } = await import('./tableText')
    const keys = ['table.agentKey.rows.noKey', 'table.apps.flicker', 'table.apps.flicker.start', 'table.dsrUIErrors.key_sync_pending'] as const
    const saved = { zh: {} as Record<string, string>, en: {} as Record<string, string> }
    for (const k of keys) for (const l of ['zh', 'en'] as const) { const v = tableText(k, l); if (v !== undefined) saved[l][k] = v }
    expect(agentKeyWords('zh', 'deepseek').rows.noKey).toBe(saved.zh['table.agentKey.rows.noKey'].replace('{agent}', 'deepseek'))
    try {
      registerMessages({ zh: { 'table.agentKey.rows.noKey': '甲 {agent}', 'table.apps.flicker': '乙', 'table.dsrUIErrors.key_sync_pending': '丙' }, en: { 'table.apps.flicker.start': 'The Zed' } })
      expect(agentKeyWords('zh', 'deepseek').rows.noKey).toBe('甲 deepseek')
      expect([registeredAppName('flicker', 'zh'), registeredAppName('flicker', 'en', 'start'), dsrErrorMessages.key_sync_pending?.zh]).toEqual(['乙', 'The Zed', '丙'])
      expect(() => registerMessages({ zh: { 'table.chat.nope': 'x' }, en: {} })).toThrow('unknown table text: table.chat.nope')
      expect(() => registerMessages({ zh: { 'table.apps.flicker.inline': 'x' }, en: {} })).toThrow('unknown table text')
    } finally {
      registerMessages(saved)
    }
  })
})

// 按规则自动放行的步骤，界面上必须能与「领队看过」区分开，
// 且**绝不能把内部码原样显示**——文案键漏到界面上本身就是缺陷。
describe('自动裁决的说法', () => {
  it('中英两侧都有，且不署名领队、不泄漏内部码', async () => {
    const { messages } = await import('./messages')
    for (const locale of ['zh', 'en'] as const) {
      const note = messages[locale]['actionCenter.flow.autoVerdictNote']
      expect(note, `${locale} 缺 autoVerdictNote`).toBeTruthy()
      // 不许出现内部码、字段名与实现词
      for (const leak of ['auto.verdict', 'actionScopes', 'workspaceWrite', 'evaluate']) {
        expect(note).not.toContain(leak)
      }
    }
    // 说明里要点明「没有再请主持看一遍」——这是本条存在的意义。
    expect(messages.zh['actionCenter.flow.autoVerdictNote']).toContain('主持')
    // 「领队」「委托」从界面文案清零；英文里 delegat 只留给点对点「委派」。
    const zhAll = messages.zh as Record<string, string>
    expect(Object.entries(zhAll).filter(([, v]) => /领队|委托/.test(v)).map(([k]) => k)).toEqual([])
    const enAll = messages.en as Record<string, string>
    expect(Object.entries(enAll).filter(([, v]) => /\blead(s|er)?\b/i.test(v)).map(([k]) => k)).toEqual([])
    expect(
      Object.entries(enAll)
        .filter(([k, v]) => /delegat/i.test(v) && !/委派/.test(zhAll[k] ?? ''))
        .map(([k]) => k),
    ).toEqual([])
  })

  it('中文界面不混用英文 agent / worker（PENDING 129）：一律叫「智能体」', () => {
    // 占位符 {agent}、标识 run_remote_agent / LaunchAgent / subagent 不算；单独成词的 agent / Agent 才算。
    const bare = /(?<![A-Za-z0-9_{.\-/])(?:agents?|workers?)(?![A-Za-z0-9_}\-/])/i
    const hits = Object.entries(messages.zh).filter(([, v]) => bare.test(v)).map(([k]) => k)
    expect(hits).toEqual([])
  })

  it('升级后续接失败：十个原因码都有中英文案，没见过的码走兜底，任何位置不露原码', () => {
    const codes = ['machine_offline', 'machine_upgrading', 'execution_denied', 'not_resumable', 'not_found', 'session_not_ended', 'lifecycle_converging', 'workspace_jail_unavailable', 'resume_unconfirmed', 'resume_failed']
    for (const lang of ['zh', 'en'] as const) {
      setLocale(lang)
      const bodies = codes.map((code) => resumeFailureNotice({ sessionId: 's1', reason: code })!.body)
      expect(new Set(bodies).size).toBe(codes.length)
      for (const b of bodies) expect(b).not.toMatch(/[a-z]+_[a-z]+/)
      for (const bad of ['some_future_code', '', undefined, 42]) {
        const n = resumeFailureNotice({ sessionId: 's1', reason: bad })
        // 空值 / 非字符串不算续接失败通知（沿用原来的处理）；没见过的字符串码走兜底。
        if (typeof bad === 'string' && bad !== '') {
          expect(n!.body).toBe(lang === 'zh' ? '请打开对话手动继续。' : 'Open the conversation to continue it yourself.')
          expect(n!.body).not.toContain(bad)
        } else expect(n).toBeNull()
      }
    }
    setLocale('zh')
    expect(resumeFailureNotice({ sessionId: 's1', reason: 'machine_offline' })).toEqual({ title: '更新后对话没有续上', body: '这台电脑更新后还没有重新上线。请打开对话手动继续。' })
    // 电脑等更新那种通知（没有 reason）不受影响。
    expect(resumeFailureNotice({ machineId: 'PC-B', target: 'v0.15.1' })).toBeNull()
    expect(upgradeWaitingNotice({ machineId: 'PC-B', machineLabel: 'PC-B' }, '')).toEqual({ title: '有一台电脑在等更新', body: '「PC-B」会在对话结束后更新。' })
    expect(upgradeWaitingNotice({ sessionId: 's1', reason: 'resume_failed' }, '').title).toBe('更新后对话没有续上')
  })
})
