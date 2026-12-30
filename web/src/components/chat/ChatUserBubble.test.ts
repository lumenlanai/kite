import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { locale } from '../../i18n'
import ChatUserBubble from './ChatUserBubble.vue'
import { fileProbeKey, type FileProbeHub } from './useFileProbe'
import { chatVideoKey, createChatVideos } from './chatVideos'
import type { ChatAttachment, ChatEntry } from './chatTypes'
import { chatEntriesOf } from '../../util/chatModel'
import type { ConvItem, ConvShell } from '../../wire/events'
import claudeShellRunning from '../../api/chatFixtures/claude-shell-running.json'
import claudeShellKill from '../../api/chatFixtures/claude-shell-kill.json'
import claudeShellSudo from '../../api/chatFixtures/claude-shell-sudo.json'
import claudeShellInterrupted from '../../api/chatFixtures/claude-shell-interrupted.json'
import claudeShellOrphan from '../../api/chatFixtures/claude-shell-orphan.json'
import codexShellSeq from '../../api/chatFixtures/codex-shell-seq.json'

// 你发出的消息上方的附件行：图片仍是缩略图卡，其余文件是文件卡，顺序与发送时一致；状态来自同一份文件状态。
type UserEntry = Extract<ChatEntry, { kind: 'user' }>
const entry = (attachments: ChatAttachment[]): UserEntry =>
  ({ kind: 'user', id: 'u1', seq: 1, turn: 1, text: '看看这几个', attachments, source: 'kite', sender: { kind: 'user', name: '' }, delivery: 'delivered' }) as UserEntry

function hub(states: Record<string, 'ok' | 'missing'>) {
  const watched: string[] = []
  const h: FileProbeHub = {
    view: (p) => ({ state: states[p] ?? 'unknown' }),
    observe: (_el, p) => {
      watched.push(p)
      return () => {}
    },
    open: vi.fn(),
    download: vi.fn(),
    downloadPhase: () => '',
    markMissing: vi.fn(),
    machineName: () => '',
    readonly: () => false,
    locate: () => null,
  }
  return { h, watched }
}

beforeEach(() => {
  setActivePinia(createPinia())
  locale.value = 'zh'
})

describe('气泡里的附件', () => {
  const atts: ChatAttachment[] = [
    { kind: 'file', path: '/ws/.kite-uploads/u1-季度报告.docx', name: '季度报告.docx', format: 'word', size: 2048 },
    { kind: 'image', path: '/ws/.kite-uploads/u2-shot.png', name: 'shot.png', url: 'data:image/png;base64,AA==' },
    { kind: 'file', path: '/ws/.kite-uploads/u3-素材.zip', name: '素材.zip', size: 4096 },
  ]

  // c_7529db661d25：视频附件（真实记录形态：kind=file、deliveredAs=as_file、format=video）与放不了的 mkv。
  const clip: ChatAttachment = { kind: 'file', path: '/ws/.kite-uploads/u5-clip.mp4', name: 'clip.mp4', mime: 'video/mp4', size: 760000, deliveredAs: 'as_file', format: 'video' }
  const mkv: ChatAttachment = { kind: 'file', path: '/ws/.kite-uploads/u6-rec.mkv', name: 'rec.mkv', size: 9000, format: 'video' }
  const withVideos = (h: FileProbeHub) => {
    const videos = createChatVideos(() => null, (p) => (p === clip.path ? 'blob:clip' : undefined), () => true)
    return { global: { plugins: [createPinia()], provide: { [fileProbeKey as symbol]: h, [chatVideoKey as symbol]: { ...videos, open: vi.fn() } } } }
  }

  it('图片仍是 AttachmentCard；docx / zip 是文件卡；视频是视频卡；顺序保持', async () => {
    const { h } = hub({})
    const w = mount(ChatUserBubble, { props: { entry: entry([...atts, clip]) }, ...withVideos(h) })
    const kinds = w.findAll('.cub-att').map((el) =>
      el.find('[data-testid="file-card"]').exists() ? `file:${el.find('[data-testid="file-card"]').attributes('data-format')}` : el.find('[data-testid="attachment-card"]').exists() ? 'image' : el.find('[data-testid="chat-video-card"]').exists() ? 'video' : '?',
    )
    expect(kinds).toEqual(['file:word', 'image', 'file:archive', 'video'])
    const card = w.get('[data-testid="chat-video-card"]')
    expect(card.attributes('data-frame')).toBe('loading')
    const video = card.get('video')
    expect(video.attributes('src')).toBe('blob:clip#t=0.1')
    expect(video.attributes('preload')).toBe('metadata')
    Object.defineProperty(video.element, 'duration', { value: 4 })
    Object.defineProperty(video.element, 'videoWidth', { value: 480 })
    await video.trigger('loadeddata')
    expect(card.attributes('data-frame')).toBe('ready')
    expect(card.get('[data-testid="chat-video-duration"]').text()).toBe('0:04')
  })

  it('状态来自文件状态：zip 已删除是虚线态、带「已删除」，没有下载按钮；只为文件卡盯路径，不为图片', () => {
    const { h, watched } = hub({ '/ws/.kite-uploads/u1-季度报告.docx': 'ok', '/ws/.kite-uploads/u3-素材.zip': 'missing' })
    const w = mount(ChatUserBubble, { props: { entry: entry(atts) }, global: { plugins: [createPinia()], provide: { [fileProbeKey as symbol]: h } } })
    const cards = w.findAll('[data-testid="file-card"]')
    expect(cards.map((c) => c.attributes('data-state'))).toEqual(['ok', 'missing'])
    expect(cards[1]!.text()).toContain('已删除')
    expect(cards[1]!.find('[data-testid="file-card-download"]').exists()).toBe(false)
    expect(cards[0]!.find('[data-testid="file-card-sub"]').text()).toBe('文档 · 2 KB')
    expect(watched.sort()).toEqual(['/ws/.kite-uploads/u1-季度报告.docx', '/ws/.kite-uploads/u3-素材.zip'])
  })

  it('点不能预览的文件卡是下载、点能预览的是打开（无扩展名下载；docx 打开）', async () => {
    const zip = { ...atts[2]!, path: '/ws/.kite-uploads/u3-素材', name: '素材' }
    const { h } = hub({ [atts[0]!.path]: 'ok', [zip.path]: 'ok' })
    const w = mount(ChatUserBubble, { props: { entry: entry([zip, atts[0]!]) }, global: { plugins: [createPinia()], provide: { [fileProbeKey as symbol]: h } } })
    const mains = w.findAll('[data-testid="file-card-main"]')
    await mains[0]!.trigger('click')
    expect(h.download).toHaveBeenCalledWith(zip.path)
    await mains[1]!.trigger('click')
    expect(h.open).toHaveBeenCalledWith(atts[0]!.path, expect.anything())
    // 视频卡：下载钮与放不了的 mkv 点画面都是下载，走同一条 probe.download。
    const v = hub({ [clip.path]: 'ok', [mkv.path]: 'ok' }).h
    const w2 = mount(ChatUserBubble, { props: { entry: entry([clip, mkv]) }, ...withVideos(v) })
    await w2.get('[data-testid="chat-video-download"]').trigger('click')
    expect(v.download).toHaveBeenLastCalledWith(clip.path)
    await w2.findAll('[data-testid="chat-video-frame"]')[1]!.trigger('click')
    expect(v.download).toHaveBeenLastCalledWith(mkv.path)
  })

  it('气泡正文里不出现暂存目录：文件在、电脑给了所在目录，用户的附件卡也不写目录', () => {
    const { h } = hub({})
    const md: ChatAttachment = { kind: 'file', path: '/ws/.kite-uploads/u4-settings-api.md', name: 'settings-api.md' }
    h.view = (p) => ({ state: 'ok', loc: { machineId: 'm1', root: '/ws', relPath: p.slice(4), name: 'settings-api.md', dirLabel: '…/ws/.kite-uploads' } })
    const w = mount(ChatUserBubble, { props: { entry: entry([...atts, md]) }, global: { plugins: [createPinia()], provide: { [fileProbeKey as symbol]: h } } })
    expect(w.text()).toContain('settings-api.md')
    expect(w.text()).not.toContain('.kite-uploads')
  })
})

describe('气泡正文', () => {
  const long = Array.from({ length: 30 }, (_, i) => `第 ${i + 1} 行：把设置接口的完整说明整理好，字段、错误码与示例都写进附件。`).join('\n')
  const restore: (() => void)[] = []
  // 按实际排版量高：只给正文那一层报出「内容比可见区域高」，其余元素照旧。
  function layout(scroll: number, client: number) {
    for (const [key, value] of [['scrollHeight', scroll], ['clientHeight', client]] as const) {
      const own = Object.getOwnPropertyDescriptor(HTMLElement.prototype, key)
      const base = own ?? Object.getOwnPropertyDescriptor(Element.prototype, key)
      Object.defineProperty(HTMLElement.prototype, key, {
        configurable: true,
        get(this: HTMLElement) { return this.classList.contains('cub-text') ? value : (base?.get?.call(this) ?? 0) },
      })
      restore.push(() => {
        if (own) Object.defineProperty(HTMLElement.prototype, key, own)
        else Reflect.deleteProperty(HTMLElement.prototype, key)
      })
    }
  }
  function clipboard() {
    const writeText = vi.fn().mockResolvedValue(undefined)
    Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText } })
    restore.push(() => void Reflect.deleteProperty(navigator, 'clipboard'))
    return writeText
  }
  afterEach(() => { restore.splice(0).reverse().forEach((f) => f()); document.body.innerHTML = '' })

  it('终端里输入的消息不另写来源；短消息不出现「查看更多」', () => {
    const w = mount(ChatUserBubble, { props: { entry: { ...entry([]), text: '完整说明已经准备好了。', source: 'terminal' } as UserEntry } })
    expect(w.get('[data-testid="chat-user-text"]').text()).toBe('完整说明已经准备好了。')
    expect(w.text()).not.toMatch(/在.+里输入|Typed in/)
    expect(w.find('[data-testid="chat-user-more"]').exists()).toBe(false)
  })

  it('超过 12 行收起，「查看更多」打开全文弹框：全文一字不差、可复制，Esc 关上后焦点回到按钮', async () => {
    layout(900, 307)
    const writeText = clipboard()
    const w = mount(ChatUserBubble, { attachTo: document.body, props: { entry: { ...entry([]), text: long } as UserEntry } })
    await flushPromises()
    const more = w.get('[data-testid="chat-user-more"]')
    expect(more.text()).toBe('查看更多')
    await more.trigger('click')
    await flushPromises()
    const dialog = document.querySelector('[data-testid="chat-user-full"]')!
    expect(dialog.getAttribute('aria-label')).toBe('消息全文')
    expect(document.querySelector('[data-testid="chat-user-full-text"]')!.textContent).toBe(long)
    ;(document.querySelector('[data-testid="chat-user-copy"]') as HTMLElement).click()
    await flushPromises()
    expect(writeText).toHaveBeenCalledTimes(1)
    expect(writeText).toHaveBeenCalledWith(long)
    expect(document.querySelector('[data-testid="chat-user-copy"]')!.textContent).toBe('已复制')
    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }))
    await flushPromises()
    expect(dialog.closest('.kd-mask')!.getAttribute('data-state')).toBe('closed')
    expect(document.activeElement).toBe(more.element)
    w.unmount()
  })

  it('英文界面的按钮与弹框标题', async () => {
    locale.value = 'en'
    layout(900, 307)
    const w = mount(ChatUserBubble, { attachTo: document.body, props: { entry: { ...entry([]), text: long } as UserEntry } })
    await flushPromises()
    const more = w.get('[data-testid="chat-user-more"]')
    expect(more.text()).toBe('View more')
    await more.trigger('click')
    await flushPromises()
    expect(document.querySelector('[data-testid="chat-user-full"]')!.getAttribute('aria-label')).toBe('Full message')
    w.unmount()
  })
})

// 用户在对话里运行的命令（判据 C9）：条目取自真实记录经投影生成的夹具（Claude 的 kill / sudo / 被中断 / 孤儿输出，Codex 的 seq 1 120），
// 每个状态一行：文案按键、不漏内部词、只有记录里有退出码且非 0 才用提醒色；没有的状态（失败、没拿到结果、输出被截断）在真实条目上改字段得到。
describe('用户运行的命令块', () => {
  const shellEntry = (fx: { items: unknown[] }, patch: Partial<ConvShell> = {}): UserEntry => {
    const e = chatEntriesOf(fx.items as ConvItem[]).find((x) => x.kind === 'user' && x.shell) as UserEntry
    return { ...e, shell: { ...e.shell!, ...patch } }
  }
  const show = (entry: UserEntry, props: Record<string, unknown> = {}) => mount(ChatUserBubble, { props: { entry, ...props }, global: { plugins: [createPinia()] } })
  const chip = (w: ReturnType<typeof show>) => w.find('[data-testid="chat-shell-chip"]')

  it('各状态的命令块：运行中 / 完成 / 错误输出 / 退出码 / 中断 / 没拿到结果 / 截断 / 折叠 / 孤儿；中英文案；不漏内部词', async () => {
    // 运行中：只有命令行与「正在运行」，没有输出区。
    let w = show(shellEntry(claudeShellRunning))
    expect(w.find('[data-testid="chat-shell"]').attributes('data-state')).toBe('running')
    expect(w.get('[data-testid="chat-shell-command"]').text()).toBe('! kill 2551014')
    expect(chip(w).text()).toBe('正在运行')
    expect(w.find('[data-testid="chat-shell-stdout"]').exists()).toBe(false)
    expect(w.text()).toContain('你运行的命令')

    // 完成、无输出（Claude 没有退出码）：不写成功 / 失败，输出区一行「没有输出」。
    w = show(shellEntry(claudeShellKill))
    expect(chip(w).exists()).toBe(false)
    expect(w.get('[data-testid="chat-shell-empty"]').text()).toBe('没有输出')
    expect(w.find('[data-testid="chat-shell"]').classes()).not.toContain('fail')

    // 带错误输出：另起一段「错误输出」，次要色、不用提醒色（错误输出不等于失败）。
    w = show(shellEntry(claudeShellSudo))
    expect(w.text()).toContain('错误输出')
    expect(w.get('[data-testid="chat-shell-stderr"]').text()).toBe('sudo: A terminal is required to authenticate')
    expect(w.find('[data-testid="chat-shell"]').classes()).not.toContain('fail')
    expect(w.find('[data-testid="chat-shell-copy-output"]').exists()).toBe(true)

    // 被中断。
    w = show(shellEntry(claudeShellInterrupted))
    expect(chip(w).text()).toBe('已中断')

    // 孤儿输出：命令行写「（命令没有记下来）」，不画 `! `。
    w = show(shellEntry(claudeShellOrphan))
    expect(w.get('[data-testid="chat-shell-command"]').text()).toBe('（命令没有记下来）')

    // Codex 的 seq 1 120（成功，退出码 0）：前 6 行，展开全部（共 120 行）/ 收起。
    w = show(shellEntry(codexShellSeq))
    expect(chip(w).text()).toBe('退出码 0')
    expect(chip(w).classes()).not.toContain('bad')
    expect(w.get('[data-testid="chat-shell-stdout"]').text().split('\n')).toHaveLength(6)
    expect(w.get('[data-testid="chat-shell-fold"]').text()).toBe('展开全部（共 120 行）')
    await w.get('[data-testid="chat-shell-fold"]').trigger('click')
    expect(w.get('[data-testid="chat-shell-stdout"]').text().endsWith('120')).toBe(true)
    expect(w.get('[data-testid="chat-shell-fold"]').text()).toBe('收起')

    // 退出码非 0：只有这时才用提醒色（块左边线与标签）。
    w = show(shellEntry(codexShellSeq, { state: 'failed', exitCode: 2 }))
    expect(chip(w).text()).toBe('退出码 2')
    expect(chip(w).classes()).toContain('bad')
    expect(w.find('[data-testid="chat-shell"]').classes()).toContain('fail')

    // 没拿到结果：如实说，并给「到终端查看」；点它向上发 geek。电脑太旧没有终端方式时不给入口。
    const lost = shellEntry(claudeShellKill, { state: 'unknown' })
    w = show(lost)
    expect(w.get('[data-testid="chat-shell-unknown"]').text()).toBe('没有拿到运行结果')
    await w.get('[data-testid="chat-shell-terminal"]').trigger('click')
    expect(w.emitted('geek')).toHaveLength(1)
    expect(show(lost, { geekless: true }).find('[data-testid="chat-shell-terminal"]').exists()).toBe(false)

    // 输出太长被截断：展开后末尾说明只显示了一部分，复制输出的悬停说明复制的是显示的部分。
    w = show(shellEntry(codexShellSeq, { truncated: true }))
    await w.get('[data-testid="chat-shell-fold"]').trigger('click')
    expect(w.get('[data-testid="chat-shell-truncated"]').text()).toBe('输出太长，这里只显示了一部分')
    expect(w.get('[data-testid="chat-shell-copy-output"]').attributes('title')).toBe('复制显示的部分')

    // 本机刚发出、还没进记录：只画命令行，状态由送达状态说。
    w = show({ ...shellEntry(claudeShellKill), shell: undefined, shellCommand: 'git status', delivery: 'unread' } as UserEntry)
    expect(w.get('[data-testid="chat-shell-command"]').text()).toBe('! git status')
    expect(w.find('[data-testid="chat-shell-stdout"]').exists()).toBe(false)
    expect(w.find('[data-testid="chat-user-delivery"]').exists()).toBe(true)

    // 命令已开始运行（送达原因 shell_running）：副行说「命令正在运行」；记录认下命令后（命令块自己说状态）不再有这一行。
    const local = { ...shellEntry(claudeShellKill), shell: undefined, shellCommand: 'sleep 20; echo done', source: 'kite', delivery: 'delivered', deliveryReason: 'shell_running', deliveryId: 'd1' } as UserEntry
    expect(show(local).get('[data-testid="chat-user-delivery"]').text()).toBe('命令正在运行')
    expect(show(shellEntry(claudeShellKill), { showDelivered: true }).find('[data-testid="chat-user-delivery"]').exists()).toBe(false)
    // 命令没能确认开始运行：说命令的事，给「在终端里查看」「放回输入框」，任何状态都没有「再发一次」；普通消息照旧有。
    const unsure = show({ ...local, delivery: 'not_confirmed', deliveryReason: undefined, keptForResend: true } as UserEntry)
    expect(unsure.get('[data-testid="chat-user-delivery"]').text()).toBe('没能确认命令开始运行')
    expect(unsure.get('[data-testid="chat-user-kept-hint"]').text()).toBe('命令可能已经在运行，再发一次会再运行一遍。')
    expect(unsure.find('[data-testid="chat-user-resend"]').exists()).toBe(false)
    expect(unsure.get('[data-testid="chat-user-open-terminal"]').text()).toBe('在终端里查看')
    expect(unsure.find('[data-testid="chat-user-put-back"]').exists()).toBe(true)
    expect(unsure.text()).not.toContain('原文留在这里')
    const plain = show({ ...entry([]), delivery: 'not_confirmed', keptForResend: true, deliveryId: 'd2' } as UserEntry)
    expect(plain.find('[data-testid="chat-user-resend"]').exists()).toBe(true)

    // 对话刚启动时没能确认：那段话可能就在终端里，先去看终端，不给「再发一次」。
    const starting = { ...entry([]), delivery: 'not_confirmed', deliveryReason: 'start_unconfirmed', keptForResend: true, deliveryId: 'd4' } as UserEntry
    const early = show(starting)
    expect(early.get('[data-testid="chat-user-delivery"]').text()).toBe('没能确认，请先看一眼终端')
    expect(early.get('[data-testid="chat-user-kept-hint"]').text()).toBe('这段话如果在终端的输入框里，按回车就能发出；没有的话，放回输入框再发。')
    expect(early.find('[data-testid="chat-user-resend"]').exists()).toBe(false)
    expect(early.get('[data-testid="chat-user-open-terminal"]').text()).toBe('在终端里查看')
    expect(early.find('[data-testid="chat-user-put-back"]').exists()).toBe(true)

    // 斜杠形正文（不论下发方式，只看正文）：写进终端后说「已发给智能体」；没能确认说命令的事，没有「再发一次」，刷新（无本地状态）后同样。
    const slash = { ...entry([]), text: '/clear', delivery: 'written', deliveryId: 'd3' } as UserEntry
    expect(show(slash).get('[data-testid="chat-user-delivery"]').text()).toBe('已发给智能体')
    const slashUnsure = show({ ...slash, delivery: 'not_confirmed', keptForResend: true } as UserEntry)
    expect(slashUnsure.get('[data-testid="chat-user-delivery"]').text()).toBe('没能确认命令已执行')
    expect(slashUnsure.get('[data-testid="chat-user-kept-hint"]').text()).toBe('命令可能已经执行，再发一次会再执行一遍。')
    expect(slashUnsure.find('[data-testid="chat-user-resend"]').exists()).toBe(false)
    expect(slashUnsure.get('[data-testid="chat-user-open-terminal"]').text()).toBe('在终端里查看')
    expect(slashUnsure.find('[data-testid="chat-user-put-back"]').exists()).toBe(true)

    // 任何一态都不漏内部词。
    for (const e of [shellEntry(claudeShellRunning), shellEntry(claudeShellSudo), shellEntry(claudeShellOrphan), shellEntry(codexShellSeq, { state: 'failed', exitCode: 2 }), lost]) {
      expect(show(e).text()).not.toMatch(/bash-|<|stdout|stderr|exitCode|undefined|\bunknown\b|\bfailed\b/)
    }

    // 英文界面：同样的键，英文文案，不混中文。
    locale.value = 'en'
    w = show(shellEntry(codexShellSeq, { state: 'failed', exitCode: 2 }))
    expect(w.text()).toContain('Command you ran')
    expect(chip(w).text()).toBe('Exit code 2')
    expect(w.get('[data-testid="chat-shell-fold"]').text()).toBe('Show all (120 lines)')
    expect(w.text()).not.toMatch(/[\u4e00-\u9fff]/)
    expect(show(shellEntry(claudeShellKill)).get('[data-testid="chat-shell-empty"]').text()).toBe('No output')
    expect(show(local).get('[data-testid="chat-user-delivery"]').text()).toBe('Command running')
    const unsureEn = show({ ...local, delivery: 'not_confirmed', deliveryReason: undefined, keptForResend: true } as UserEntry)
    expect(unsureEn.get('[data-testid="chat-user-open-terminal"]').text()).toBe('View in terminal')
    expect(unsureEn.text()).not.toMatch(/[\u4e00-\u9fff]/)
    const earlyEn = show(starting)
    expect(earlyEn.get('[data-testid="chat-user-kept-hint"]').text()).toContain('press Enter there to send it')
    expect(earlyEn.find('[data-testid="chat-user-resend"]').exists()).toBe(false)
    expect(show({ ...slash, delivery: 'written' } as UserEntry).get('[data-testid="chat-user-delivery"]').text()).toBe('Sent to the agent')
  })
})
