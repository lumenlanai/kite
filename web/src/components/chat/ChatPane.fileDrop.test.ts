// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { nextTick } from 'vue'
import { locale } from '../../i18n'
import { convKey, useConvStore } from '../../stores/conv'
import type { ConvItem } from '../../wire/events'
import type { Session } from '../../wire/view'
import ChatPane from './ChatPane.vue'

// 右侧文件栏拖进对话：路径文本放进输入框光标处，不走附件上传；跨电脑与系统文件夹照旧给提示。
const STUBS = { ChatStaged: true, ChatRecordBar: true, SwitchModelPop: true, SwitchStatusBar: true, DraftConflictDialog: true, ConfirmDialog: true, RouterLink: true }
const session = { id: 's1', machineId: 'm1', agent: 'codex', vendor: 'codex', kind: 'agent', tui: true, running: true, workspace: '/ws/proj' } as unknown as Session
const user: ConvItem = { id: 'u1', seq: 1, kind: 'user', text: 'hi' } as ConvItem

function seed() {
  const conv = useConvStore()
  vi.spyOn(conv, 'watch').mockReturnValue(() => {})
  conv.entries[convKey('s1', 'live')] = {
    items: [user], epoch: 'e1', rev: 0, lastSeq: 1, live: null, olderSeq: 0,
    support: { vendor: 'codex', version: '1', supported: true }, hydrated: true, loadFailed: false, unavailable: null, loadingOlder: false, watchers: 1, record: null, recordTries: 0,
    newerSeq: 0, detached: false, loadingNewer: false, tailNew: false, jump: null, nav: null, navState: 'none', viewport: null,
  }
}
const REF = 'application/x-kite-fileref'
const ref = (over = {}) => JSON.stringify({ machineId: 'm1', root: '/ws/proj', relPath: 'src/a.ts', isDir: false, ...over })
function dt(data: Record<string, string>, extra: Record<string, unknown> = {}) {
  return { types: Object.keys(data), getData: (k: string) => data[k] ?? '', items: [], files: [], ...extra }
}
async function setup() {
  seed()
  const w = mount(ChatPane, { props: { session }, global: { stubs: STUBS }, attachTo: document.body })
  await nextTick()
  await nextTick()
  const zone = w.get('[data-testid="chat-view"]')
  const box = () => w.get('textarea').element as HTMLTextAreaElement
  return { w, zone, box }
}
const drop = async (zone: { trigger: (n: string, o?: object) => Promise<void> }, data: Record<string, string>, extra = {}) => {
  await zone.trigger('drop', { dataTransfer: dt(data, extra) })
  await nextTick()
  await nextTick()
}

beforeEach(() => { setActivePinia(createPinia()); locale.value = 'zh' })
afterEach(() => { vi.restoreAllMocks(); locale.value = 'zh'; document.body.innerHTML = '' })

describe('拖文件栏的文件进对话', () => {
  it('文件：插相对路径，前后各一个空格，不进附件', async () => {
    const { w, zone, box } = await setup()
    await drop(zone, { [REF]: ref() })
    expect(box().value).toBe('src/a.ts ')
    expect(w.find('[data-testid="chat-composer-notice"]').exists()).toBe(false)
    expect(w.find('[data-testid="attachment-tray"]').exists()).toBe(false)
  })

  it('目录：路径末尾带「/」', async () => {
    const { zone, box } = await setup()
    await drop(zone, { [REF]: ref({ relPath: 'src', isDir: true }) })
    expect(box().value).toBe('src/ ')
  })

  it('文件栏的根不是本对话工作目录：插绝对路径', async () => {
    const { zone, box } = await setup()
    await drop(zone, { [REF]: ref({ root: '/other/lib', relPath: 'pkg/b.go' }) })
    expect(box().value).toBe('/other/lib/pkg/b.go ')
  })

  it('输入框有字：插在光标处，两边留空格', async () => {
    const { zone, box } = await setup()
    const el = box()
    el.focus()
    el.value = '看看后面的'
    el.dispatchEvent(new Event('input'))
    await nextTick()
    el.setSelectionRange(2, 2)
    await drop(zone, { [REF]: ref() })
    expect(box().value).toBe('看看 src/a.ts 后面的')
  })

  it('不是这台电脑的文件：不插入，说一句只能拖入这台电脑上的文件', async () => {
    const { w, zone, box } = await setup()
    await drop(zone, { [REF]: ref({ machineId: 'm2' }) })
    expect(box().value).toBe('')
    expect(w.get('[data-testid="chat-composer-notice"]').text()).toBe('只能拖入这台电脑上的文件')
  })

  it('英文界面说英文', async () => {
    locale.value = 'en'
    const { w, zone } = await setup()
    await drop(zone, { [REF]: ref({ machineId: 'm2' }) })
    expect(w.get('[data-testid="chat-composer-notice"]').text()).toBe('Only files on this computer can be dragged in')
  })

  it('从电脑系统拖进来的文件夹：照旧提示，不插入', async () => {
    const { w, zone, box } = await setup()
    const items = [{ webkitGetAsEntry: () => ({ isDirectory: true }) }]
    await drop(zone, { 'text/plain': '' }, { items, types: ['Files'] })
    expect(box().value).toBe('')
    expect(w.get('[data-testid="chat-composer-notice"]').text()).toBe('不能发送文件夹，可以压缩后再发')
  })

  it('拖到对话上方时显示与拖文件一致的落点高亮，松手后消失', async () => {
    const { w, zone } = await setup()
    expect(w.find('.chat-dropping').exists()).toBe(false)
    await zone.trigger('dragenter', { dataTransfer: dt({ [REF]: ref() }) })
    expect(w.find('.chat-dropping').exists()).toBe(true)
    await drop(zone, { [REF]: ref() })
    expect(w.find('.chat-dropping').exists()).toBe(false)
  })
})
