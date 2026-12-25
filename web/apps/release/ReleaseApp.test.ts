// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createKiteApp, type HostLink } from '../../packages/kite-app-ui/src'
import { toastItems } from '../../packages/kite-app-ui/src/toast'
import { createOutput } from './output'
import ReleaseApp from './ReleaseApp.vue'
import { sampleSource } from './sample'
import type { ReleaseSource } from './types'

// 从应用的入口走：给一个地址，看页面上的字、按钮，以及一共向数据源要了什么。
const asked: string[] = []
let hidden = false
let open: VueWrapper | undefined
const opened: unknown[] = []
function host(path: string, locale: string): HostLink {
  return {
    request: async (method, params) => (method === 'kite/host.open' ? (opened.push(params), { changed: false }) : method === 'ui/initialize' ? { hostContext: { theme: 'light', locale, timeZone: 'UTC', 'com.lumenlan.kite/route': { path, query: {} } } } : {}),
    notify() {}, onNotification() {}, close() {},
  }
}
function recorded() {
  const sample = sampleSource()
  const source = new Proxy(sample, {
    get(target, key: keyof typeof sample) {
      const method = target[key] as (...args: unknown[]) => unknown
      return ['watch', 'push', 'add'].includes(key) ? method : (...args: unknown[]) => { asked.push([key, ...args.filter((a) => a !== undefined).map((a) => (typeof a === 'object' ? JSON.stringify(a) : a))].join(' ')); return method(...args) }
    },
  })
  return { sample, source: source as ReleaseSource, output: createOutput(source) }
}
async function show(path: string, from = recorded(), locale = 'zh-CN') {
  open?.unmount()
  const app = createKiteApp(host(path, locale))
  await app.ready
  open = mount(ReleaseApp, { props: { app, source: from.source, output: from.output }, attachTo: document.body })
  await flushPromises()
  return open
}
const click = async (w: VueWrapper, selector: string) => { await w.get(selector).trigger('click'); await flushPromises() }
const flip = async (to: boolean) => { hidden = to; document.dispatchEvent(new Event('visibilitychange')); await flushPromises() }

beforeEach(() => {
  asked.length = 0
  hidden = false
  toastItems.value = []
  vi.spyOn(document, 'hidden', 'get').mockImplementation(() => hidden)
})
afterEach(() => { open?.unmount(); open = undefined; vi.restoreAllMocks() })

describe('发布应用', () => {
  it('每种状态都写清结果、原因和能点的按钮', async () => {
    const cases: [string, string, string, string[]][] = [
      ['awaiting_approval', '等你确认', '', ['去确认', '停止']],
      ['running', '正在发布', '', ['暂停', '停止']],
      ['paused', '已暂停', '', ['继续', '停止']],
      ['finishing', '正在收尾', '正在停止，等「确认新版本已上线」返回', []],
      ['succeeded', '已发布', '', []],
      ['failed', '没有发布成功', '这一步没有成功', []],
      ['undone', '已退回', '', []],
      ['stopped', '已停止', '', []],
      ['rejected', '你没有同意', '', []],
      ['expired', '确认已过期', '', []],
      ['stale', '内容有变化', '内容有变化，需要重新确认', []],
      ['cleanup_failed', '有东西没清理掉', '服务器可能还开着，请到云厂商控制台关闭', ['我已处理', '重试']],
      ['step_failed', '已停下', '这一步没有成功\n代码仓：没有这个工作流', ['重试', '停止']],
      ['step_timed_out', '已停下', '等了太久没有结果', ['重试', '停止']],
      ['check_mismatch', '已停下', '检查结果与预期不符', ['重试', '停止']],
      ['result_unknown', '已停下', '不确定这一步有没有生效', ['已经生效', '没有生效', '停止']],
      ['over_budget', '已停下', '价格超过了你同意的上限', ['停止']],
      ['price_unknown', '已停下', '查不到价格', ['重试', '停止']],
      ['plugin_changed', '已停下', '代码仓 更新过，需要重新确认', ['继续', '停止']],
      ['dependency_blocked', '已停下', '用到的服务 现在不能用', ['继续', '停止']],
      ['target_not_owned', '已停下', '要删除的不是这次新建的，没有删除', ['停止']],
      ['policy_denied', '已停下', '你关闭了这项权限', ['继续', '停止']],
      ['machine_offline', '已停下', '电脑 不在线', ['停止']],
      ['script_mismatch', '已停下', '脚本与你确认的不一致', ['停止']],
      ['resource_lost', '正在收尾', '服务器被云厂商收回了', ['重新打开']],
      ['needs_person', '已停下', '需要你处理', ['继续', '停止']],
      ['by_agent', '已暂停', '', ['继续', '停止']],
      ['vendor_unreachable', '正在收尾', '连不上云厂商，没法确认服务器是否已关闭', ['我已在控制台确认']],
      ['closed', '已关闭', '', []],
      ['asking', '等你确认', '', ['去确认', '停止']],
      ['undoAsked', '正在发布', '', ['去确认', '暂停', '停止']],
      ['checkingOff', '正在收尾', '正在确认服务器已关闭', []],
    ]
    for (const [path, state, note, buttons] of cases) {
      const w = await show(`/${path}`)
      const seen = [w.get('[data-testid="release-state"]').text(), w.get('[data-testid="release-note"]').element.textContent, w.findAll('[data-testid="release-actions"] button').map((b) => b.text())]
      expect(seen, path).toEqual([state, note, buttons])
    }
    const on = await show('/open')
    expect(on.get('[data-testid="release-note"]').text()).toMatch(/^\d\d:\d\d 自动关闭，已花约 ¥0\.12$/)
    expect(on.findAll('[data-testid="release-actions"] button').map((b) => b.text())).toEqual(['访问', '现在关闭'])
    // 收尾里的步骤不算第几步
    expect(on.get('[data-testid="release-card"]').text()).toContain('第 4 步，共 4 步')
    expect((await show('/cleanup_failed')).get('[data-testid="release-card"]').text()).not.toContain('第')
    const en = await show('/step_failed', recorded(), 'en-US')
    expect(en.get('[data-testid="release-card"]').text()).toContain('Stopped and needs attention')
    expect(en.get('[data-testid="release-note"]').element.textContent).toBe('This step didn’t succeed\nCode host: there is no such workflow')
  })

  it('界面重建后从上次读到的那一行接着读，在后台时不取', async () => {
    const from = recorded()
    const run = 'running-release'
    let w = await show(`/running/${run}`, from)
    await click(w, '[data-output="online"]')
    expect(asked.filter((x) => x.startsWith('output'))).toEqual([`output ${run} online`])
    w = await show(`/running/${run}`, from)
    from.sample.add(run, 'online', 'version 0.54.0')
    asked.length = 0
    await click(w, '[data-output="online"]')
    expect(asked).toEqual([`output ${run} online {"after":130}`])
    expect(w.findAll('.release-line')).toHaveLength(41)
    expect(w.get('.release-line:last-child').text()).toBe('version 0.54.0')

    asked.length = 0
    await flip(true)
    from.sample.push({ runId: run, rev: 6, state: 'running' })
    from.sample.push({ runId: run, rev: 7, state: 'running' })
    await flushPromises()
    expect(asked).toEqual([])
    await flip(false)
    expect(asked.sort()).toEqual([`output ${run} online {"after":131}`, `run ${run}`])
  })

  it('没有成功的提示浮在上面，页面里一个节点也不多', async () => {
    const from = recorded()
    from.sample.control = async () => { throw new Error('flow_rev_conflict') }
    const w = await show('/step_failed', from)
    const shape = () => w.get('.k-main').element.outerHTML.replace(/\d\d:\d\d/g, '')
    const before = shape()
    await click(w, '[data-act="retry"]')
    expect(w.get('[data-testid="k-toasts"]').text()).toBe('没有成功，请重试')
    expect(shape()).toBe(before)
    toastItems.value = []
    await flushPromises()
    expect(shape()).toBe(before)
  })

  it('每一层只取看得见的内容，步骤输出和步骤内容点了才取', async () => {
    let w = await show('/')
    expect(asked).toEqual(['products'])
    asked.length = 0
    w = await show('/example')
    expect(asked).toEqual(['now example', 'history example'])
    asked.length = 0
    await click(w, '[data-key="environment"]')
    expect(asked).toEqual(['history example environment'])
    asked.length = 0
    await click(w, '[data-testid="release-steps"]')
    expect(asked).toEqual(['run example-release'])
    asked.length = 0
    await click(w, '[data-testid="release-content"]')
    expect(asked).toEqual(['flow example-release'])
    // 确认卡与授权弹框都请云鸢打开，只带这次运行的编号
    await click(await show('/asking/asking-environment'), '[data-testid="release-card-open"]')
    await click(await show('/succeeded/succeeded-release'), '[data-testid="release-grant"]')
    expect(opened).toEqual([{ target: 'flow.card', runId: 'asking-environment' }, { target: 'flow.grant', runId: 'succeeded-release' }])
  })
})
