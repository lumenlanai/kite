// @vitest-environment jsdom
// 行数未知时不写 +0 / −0（XKW6 追加 3）：原生记录只给了被改文件的路径、没给行数时，增删行数两项都缺省，
// 界面上只写文件名；明确为 0 才写 +0 / −0。凡是写行数的地方都核对：动作行（合并行与逐条）、变更小条、变更卡（合计与逐个文件）、看改动的框。
import { afterEach, beforeEach, describe, expect, it } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { locale } from '../../i18n'
import claudeBashEdits from '../../api/chatFixtures/claude-bash-edits.json'
import { chatEntriesOf } from '../../util/chatModel'
import type { ConvItem } from '../../wire/events'
import { chatEditsKey } from './chatEdits'
import ChatActionRow from './ChatActionRow.vue'
import ChatChangesBar from './ChatChangesBar.vue'
import ChatSummaryCard from './ChatSummaryCard.vue'
import ChatDiffViewer from './ChatDiffViewer.vue'
import { baseName, chatRows, lineCounts, sumLineCounts, type ActionEntry, type WorkdirFile } from './chatTypes'

let n = 0
const edit = (path: string, counts: { added?: number; removed?: number }): ActionEntry =>
  ({ kind: 'action', id: `e${++n}`, seq: n, turn: 1, tool: 'Edit', actionKind: 'edit', summary: { path }, status: 'done', change: { path, op: 'modify', ...counts } }) as ActionEntry
const file = (path: string, counts: { added?: number; removed?: number }, over: Partial<WorkdirFile> = {}): WorkdirFile => ({ path, status: 'modified', ...counts, ...over })

/** 某个元素里写出来的「+a −r」，没有就是 null。 */
const nums = (el: Element | null | undefined) => (el ? el.textContent!.replace(/\s+/g, '') : null)

beforeEach(() => {
  locale.value = 'zh'
  setActivePinia(createPinia())
})
afterEach(() => {
  document.body.innerHTML = ''
})

describe('lineCounts / sumLineCounts', () => {
  it('两项都缺省 = 不知道；明确为 0 是 0；只缺一项按 0', () => {
    expect(lineCounts({})).toBeNull()
    expect(lineCounts(undefined)).toBeNull()
    expect(lineCounts({ added: 0, removed: 0 })).toEqual({ added: 0, removed: 0 })
    expect(lineCounts({ added: 3 })).toEqual({ added: 3, removed: 0 })
  })
  it('合计：有一项不知道就不给；二进制不算；一项都没有也不给', () => {
    expect(sumLineCounts([{ added: 1, removed: 2 }, {}])).toBeNull()
    expect(sumLineCounts([{ added: 1, removed: 2 }, { added: 0, removed: 0 }])).toEqual({ added: 1, removed: 2 })
    expect(sumLineCounts([{ added: 1, removed: 0 }, { binary: true }])).toEqual({ added: 1, removed: 0 })
    expect(sumLineCounts([undefined, null])).toBeNull()
  })
})

describe('动作行', () => {
  it('行数缺省：合并行与逐条都不写 +0 / −0，文件名照常', async () => {
    const w = mount(ChatActionRow, { attachTo: document.body, props: { kind: 'edit', actions: [edit('/w/a.md', {}), edit('/w/b.md', {})] } })
    expect(w.find('.car-head .car-delta').exists()).toBe(false)
    await w.find('.car-head').trigger('click')
    expect(w.findAll('.car-item').length).toBe(2)
    expect(w.findAll('.car-item .car-delta').length).toBe(0)
    expect(w.text()).not.toMatch(/\+0|−0/)
    expect(w.text()).toContain('a.md')
  })
  it('明确为 0：合并行与逐条照常写 +0 −0', async () => {
    const w = mount(ChatActionRow, { attachTo: document.body, props: { kind: 'edit', actions: [edit('/w/a.md', { added: 0, removed: 0 }), edit('/w/b.md', { added: 0, removed: 0 })] } })
    expect(nums(w.find('.car-head .car-delta').element)).toBe('+0−0')
    await w.find('.car-head').trigger('click')
    expect(w.findAll('.car-item .car-delta').map((x) => nums(x.element))).toEqual(['+0−0', '+0−0'])
  })
  it('一条知道、一条不知道：合并行不写合计，逐条只写知道的那条', async () => {
    const w = mount(ChatActionRow, { attachTo: document.body, props: { kind: 'edit', actions: [edit('/w/a.md', { added: 3, removed: 1 }), edit('/w/b.md', {})] } })
    expect(w.find('.car-head .car-delta').exists()).toBe(false)
    await w.find('.car-head').trigger('click')
    expect(w.findAll('.car-item .car-delta').map((x) => nums(x.element))).toEqual(['+3−1'])
  })
})

describe('变更小条与变更卡', () => {
  const bar = (files: WorkdirFile[]) => mount(ChatChangesBar, { attachTo: document.body, props: { workdir: { state: 'ok', machineId: 'm', root: '/w', files, foreign: false }, sources: [], edited: [] } })
  const card = (files: WorkdirFile[]) => mount(ChatSummaryCard, { attachTo: document.body, props: { files, foreign: false, sources: [], edited: [], root: '/w', phases: {} } })

  it('行数缺省：小条与卡的合计都不写，卡上逐个文件只写文件名', () => {
    const files = [file('a.md', {}), file('b.md', {})]
    expect(bar(files).find('.ccb-num').exists()).toBe(false)
    const c = card(files)
    expect(c.find('.csc-head .csc-num, h3 .csc-num').exists()).toBe(false)
    expect(c.findAll('[data-testid="chat-summary-file"] .csc-num').length).toBe(0)
    expect(c.text()).not.toMatch(/\+0|−0/)
    expect(c.findAll('[data-testid="chat-summary-file"]').length).toBe(2)
  })
  it('明确为 0：照常写 +0 −0', () => {
    const files = [file('a.md', { added: 0, removed: 0 })]
    expect(nums(bar(files).find('.ccb-num').element)).toBe('+0−0')
    const c = card(files)
    expect(nums(c.find('h3 .csc-num').element)).toBe('+0−0')
    expect(c.findAll('[data-testid="chat-summary-file"] .csc-num').map((x) => nums(x.element))).toEqual(['+0−0'])
  })
  it('有的知道有的不知道：合计不写（不拿不全的数当总数），知道的那个文件照写', () => {
    const files = [file('a.md', { added: 5, removed: 2 }), file('b.md', {})]
    expect(bar(files).find('.ccb-num').exists()).toBe(false)
    const c = card(files)
    expect(c.find('h3 .csc-num').exists()).toBe(false)
    expect(c.findAll('[data-testid="chat-summary-file"] .csc-num').map((x) => nums(x.element))).toEqual(['+5−2'])
  })
})

describe('看改动的框', () => {
  const viewer = async (f: WorkdirFile) => {
    const w = mount(ChatDiffViewer, { attachTo: document.body, props: { file: f, load: async () => '' } })
    await flushPromises()
    return w
  }
  it('行数缺省：表头只写文件名，不写 +0 / −0', async () => {
    await viewer(file('src/a.ts', {}))
    const head = document.querySelector('[data-testid="diff-viewer-panel"] .cdv-head')
    expect(head).not.toBeNull()
    expect(head!.querySelector('.cdv-num')).toBeNull()
    expect(head!.textContent).toContain('a.ts')
  })
  it('明确为 0：表头写 +0 −0', async () => {
    await viewer(file('src/a.ts', { added: 0, removed: 0 }))
    expect(nums(document.querySelector('[data-testid="diff-viewer-panel"] .cdv-head .cdv-num'))).toBe('+0−0')
  })
})

describe('命令改动的文件', () => {
  it('命令改动的文件：删除了 / 创建了，行数与这一次的差异照常；中英文案', async () => {
    // 真实记录生成的夹具（Claude 的 Bash 工具结果里记下的改动）：cp 新建、rm 删除，各自单独成行
    const rows = chatRows(chatEntriesOf(claudeBashEdits.items as unknown as ConvItem[]))
    const actions = rows.flatMap((r) => (r.type === 'actions' ? r.actions : []))
    const del = actions.find((a) => a.actionKind === 'delete')!
    const cre = actions.find((a) => a.actionKind === 'write' && a.summary.command)!
    expect([del.change?.op, cre.change?.op]).toEqual(['delete', 'create'])
    const mounted = (kind: 'delete' | 'write' | 'edit', a: ActionEntry[]) =>
      mount(ChatActionRow, { attachTo: document.body, props: { kind, actions: a }, global: { provide: { [chatEditsKey as symbol]: { open() {} } } } })
    // Codex 的 apply_patch 删文件：同样叫「删除了」，没有留下内容、不写行数、没有命令小字
    const codex = chatEntriesOf([{ id: 'c1', seq: 1, kind: 'action', at: 1, state: 'done', actionKind: 'edit', tool: 'apply_patch', summary: { path: '/w/old.md' }, changes: [{ path: '/w/old.md', op: 'delete', diffable: false }] } as unknown as ConvItem])
      .find((e) => e.kind === 'action') as ActionEntry
    expect(codex.actionKind).toBe('delete')
    const removed = del.change!.removed!
    for (const [lang, t] of [['zh', { del: `删除了 ${baseName(del.summary.path!)}`, cre: `创建了 ${baseName(cre.summary.path!)}`, codex: '删除了 old.md' }], ['en', { del: `Deleted ${baseName(del.summary.path!)}`, cre: `Created ${baseName(cre.summary.path!)}`, codex: 'Deleted old.md' }]] as const) {
      locale.value = lang
      const d = mounted('delete', [del])
      expect(d.find('.car-title').text()).toBe(t.del)
      expect(nums(d.find('.car-head .car-delta').element)).toBe(`+0−${removed}`)
      await d.find('.car-head').trigger('click')
      // 展开：文件名可点（看这一次删了什么），名字下面一行小字是那条命令
      expect(d.find('[data-testid="chat-action-edit-open"]').exists()).toBe(true)
      expect(d.find('.car-cmd').text()).toBe(del.summary.command!.split('\n')[0])
      expect(d.text()).not.toMatch(/bashEditDiff|delete|changes/)
      const c = mounted('write', [cre])
      expect(c.find('.car-title').text()).toBe(t.cre)
      expect(nums(c.find('.car-head .car-delta').element)).toBe(`+${cre.change!.added}−0`)
      const x = mounted('delete', [codex])
      expect(x.find('.car-title').text()).toBe(t.codex)
      expect(x.find('.car-head .car-delta').exists()).toBe(false)
      await x.find('.car-head').trigger('click')
      expect(x.find('.car-cmd').exists()).toBe(false)
      expect(x.find('[data-testid="chat-action-edit-open"]').exists()).toBe(false)
    }
    // 命令改了文件、记录里没有新建 / 删除标记：编辑了，不写行数，名字不可点
    const plain = { ...del, actionKind: 'edit', change: { path: del.change!.path, op: 'modify', diffable: false } } as ActionEntry
    const p = mounted('edit', [plain])
    expect(p.find('.car-head .car-delta').exists()).toBe(false)
    await p.find('.car-head').trigger('click')
    expect(p.find('[data-testid="chat-action-edit-open"]').exists()).toBe(false)
  })
})
