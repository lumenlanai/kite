// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createKiteApp, KiteAppError, type HostLink } from '../../packages/kite-app-ui/src'
import { toastItems } from '../../packages/kite-app-ui/src/toast'
import { createOutput } from './output'
import ReleaseApp from './ReleaseApp.vue'
import { sampleHost } from './sample'
import { liveSource } from './source'

// 从应用的入口走：给一个地址，云鸢按真实返回的样子作答，看页面上的字、按钮，以及一共向云鸢要了什么。
const asked: string[] = []
let hidden = false
let open: VueWrapper | undefined
const opened: unknown[] = []
function host(path: string, locale: string, sample: ReturnType<typeof sampleHost>): HostLink {
  return {
    request: async (method, params) => {
      if (method !== 'tools/call') return reply(method, params)
      const { name, arguments: args } = params as { name: string; arguments: Record<string, unknown> }, got = sample.answer(name, args)
      asked.push(`${name.slice(5)} ${JSON.stringify(args)}`)
      if (got.status === 'failed') throw new KiteAppError('给智能体的说明', 'mcp_tool_failed', -32008, { toolCode: got.code, detail: { message: '给智能体的说明' } })
      return got.result
    },
    notify() {}, onNotification: (handler) => sample.watch((e) => handler('ui/notifications/host-context-changed', { runs: [e] })), close() {},
  }
  function reply(method: string, params: unknown) {
    return (method === 'kite/host.open' ? (opened.push(params), { changed: false }) : method === 'ui/initialize' ? { hostContext: { theme: 'light', locale, timeZone: 'UTC', 'com.lumenlan.kite/route': { path: path.split('?')[0], query: Object.fromEntries(new URLSearchParams(path.split('?')[1])) } } } : {})
  }
}
const recorded = (how?: Parameters<typeof sampleHost>[0]) => ({ sample: sampleHost(how), kept: undefined as ReturnType<typeof createOutput> | undefined })
async function show(path: string, from = recorded(), locale = 'zh-CN') {
  open?.unmount()
  const app = createKiteApp(host(path, locale, from.sample)), source = liveSource(app)
  await app.ready
  from.kept ??= createOutput(source)
  open = mount(ReleaseApp, { props: { app, source, output: from.kept }, attachTo: document.body })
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
      ['cleanup_failed', '有东西没清理掉', '服务器可能还开着，请到云厂商控制台关闭', ['去处理']],
      ['step_failed', '已停下', '这一步没有成功', ['重试', '停止']],
      ['step_timed_out', '已停下', '等了太久没有结果', ['重试', '停止']],
      ['check_mismatch', '已停下', '检查结果与预期不符', ['重试', '停止']],
      ['result_unknown', '已停下', '不确定这一步有没有生效', ['去处理', '停止']],
      ['over_budget', '已停下', '价格超过了你同意的上限', ['继续', '停止']],
      ['price_unknown', '已停下', '查不到价格', ['继续', '停止']],
      ['plugin_changed', '已停下', '代码仓 更新过，需要重新确认', ['继续', '停止']],
      ['dependency_blocked', '已停下', '代码仓 现在不能用', ['继续', '停止']],
      ['target_not_owned', '已停下', '要删除的不是这次新建的，没有删除', ['停止']],
      ['policy_denied', '已停下', '你关闭了这项权限\n重新打开这项权限后，点「继续」', ['继续', '停止']],
      ['machine_offline', '已停下', '工作站 不在线', ['继续', '停止']],
      ['script_mismatch', '已停下', '脚本与你确认的不一致', ['继续', '停止']],
      ['resource_lost', '正在收尾', '服务器被示例云收回了', ['重新打开']],
      ['needs_person', '已停下', '需要你处理', ['重试', '停止']],
      ['by_agent', '已暂停', '', ['继续', '停止']],
      ['vendor_unreachable', '正在收尾', '连不上示例云，没法确认服务器是否已关闭', ['去处理']],
      ['closed', '已关闭', '', []],
      ['asking', '等你确认', '', ['去确认', '停止']],
      ['undoAsked', '正在发布', '', ['去确认', '暂停', '停止']],
      ['checkingOff', '正在收尾', '正在确认服务器已关闭', []],
    ]
    for (const [path, state, note, buttons] of cases) {
      const w = await show(`/${path}`)
      const seen = [w.get('[data-testid="release-state"]').text(), w.get('[data-testid="release-note"]').element.textContent, w.findAll('[data-testid="release-actions"] button').map((b) => b.text())]
      expect(seen, path).toEqual([state, note, buttons])
      // 最该点的最多一个，停止类从不突出
      expect(w.findAll('[data-testid="release-actions"] .is-primary').map((b) => b.text()), path).toEqual(buttons.slice(0, 1).filter((b) => !['暂停', '停止'].includes(b)))
    }
    const on = await show('/open')
    expect(on.get('[data-testid="release-note"]').text()).toMatch(/^\d\d:\d\d 自动关闭，已花约 ¥0\.12$/)
    expect(on.findAll('[data-testid="release-actions"] button').map((b) => b.text())).toEqual(['打开', '现在关闭'])
    // 收尾里的步骤不算第几步
    expect(on.get('[data-testid="release-card"]').text()).toContain('第 4 步，共 4 步')
    expect(on.get('[data-testid="release-time"]').text()).toMatch(/^验收环境\d+月\d+日 \d\d:\d\d · 用时 \d\d:\d\d$/)
    const left = await show('/cleanup_failed')
    expect(left.get('[data-testid="release-card"]').text()).not.toContain('第')
    // 没清理完仍占着，不能再开始一次
    expect(left.get('[data-start]').attributes()).toMatchObject({ disabled: '', title: '0.54.1-rc1 还没清理完' })
    const en = await show('/step_failed', recorded(), 'en-US')
    expect(en.get('[data-testid="release-card"]').text()).toContain('Stopped and needs attention')
    expect(en.get('[data-testid="release-note"]').element.textContent).toBe('This step didn’t succeed')
  })

  it('界面重建后从上次读到的那一行接着读，在后台时不取', async () => {
    const from = recorded()
    const run = 'running-release'
    let w = await show(`/running/${run}`, from)
    await click(w, '[data-output="online"]')
    const lines = (after?: number) => `get_flow_run ${JSON.stringify({ runId: run, limit: 50, stepId: 'online', after })}`
    expect(asked).toContain(`get_flow_run ${JSON.stringify({ runId: run, limit: 50, stepId: 'online' })}`)
    w = await show(`/running/${run}`, from)
    from.sample.add(run, 'online', 'version 0.54.0')
    asked.length = 0
    await click(w, '[data-output="online"]')
    expect(asked).toEqual([lines(130)])
    expect(w.findAll('.release-line')).toHaveLength(51)
    expect(w.get('.release-line:last-child').text()).toBe('version 0.54.0')

    asked.length = 0
    await flip(true)
    from.sample.push({ runId: run, rev: 6, state: 'running' })
    from.sample.push({ runId: run, rev: 7, state: 'running' })
    await flushPromises()
    expect(asked).toEqual([])
    await flip(false)
    expect(asked.sort()).toEqual([`get_flow_run ${JSON.stringify({ runId: run, limit: 1 })}`, lines(131)])
  })

  it('没有成功的提示浮在上面，页面里一个节点也不多', async () => {
    const w = await show('/step_failed', recorded({ act: 'flow_rev_conflict' }))
    const shape = () => w.get('.k-main').element.outerHTML.replace(/\d\d:\d\d/g, '')
    const before = shape()
    asked.length = 0
    await click(w, '[data-act="retry"]')
    // 被挡回只重取，不替用户再发一次
    expect(asked.map((x) => x.split(' ')[0])).toEqual(['control_flow_run', 'list_flows', 'get_flow_run'])
    expect(w.get('[data-testid="k-toasts"]').text()).toBe('刚刚有变化，这一步没有做')
    expect(shape()).toBe(before)
    toastItems.value = []
    await flushPromises()
    expect(shape()).toBe(before)
  })

  it('每一层只取看得见的内容，步骤输出和步骤内容点了才取', async () => {
    let w = await show('/')
    const took = () => asked.map((x) => { const [name, args] = [x.split(' ')[0], JSON.parse(x.slice(x.indexOf(' ')))]; return [name, args.runId ?? args.productId ?? args.flowId, args.kind, args.plan && 'plan'].filter(Boolean).join(' ') })
    expect(took()).toEqual(['list_flows'])
    asked.length = 0
    w = await show('/example')
    expect(took()).toEqual(['list_flows', 'list_flow_runs example', 'get_flow_run example-release', 'get_flow_run example-environment'])
    asked.length = 0
    await click(w, '[data-key="environment"]')
    expect(took()).toEqual(['list_flow_runs example environment'])
    asked.length = 0
    await click(w, '[data-testid="release-steps"]')
    expect(took()).toEqual(['get_flow_run example-release'])
    asked.length = 0
    await click(w, '[data-testid="release-content"]')
    expect(took()).toEqual(['get_flow_run example-release plan', 'get_flow example/release'])
    // 确认卡与授权弹框都请云鸢打开，只带这次运行的编号
    await click(await show('/asking/asking-environment'), '[data-act="card"]')
    await click(await show('/succeeded/succeeded-release'), '[data-testid="release-grant"]')
    expect(opened).toEqual([{ target: 'flow.card', runId: 'asking-environment' }, { target: 'flow.grant', runId: 'succeeded-release' }])
  })

  it('没有步骤、被挡、内容过期都写清楚去处，从别处带来的版本先填好', async () => {
    expect((await show('/example', recorded({ empty: true }))).get('[data-testid="release-none"]').text()).toBe('还没有发布步骤让智能体来写')
    for (const [no, say] of [['app_disabled', '「发布」已停用，请到插件页打开'], ['app_permission_required', '「发布」没有查看这些内容的权限'], ['app_unavailable', '暂时连不上，请稍后重试']]) expect((await show('/', recorded({ no }))).text(), no).toContain(say)
    let w = await show('/stopped?start=release&version=0.54.0', recorded({ act: 'flow_plan_stale' }))
    expect((w.get('[data-testid="release-version"]').element as HTMLInputElement).value).toBe('0.54.0')
    await click(w, '[data-testid="release-next"]')
    expect(w.get('[data-testid="release-answer"]').text()).toBe('内容刚刚有变化，请再点一次「继续」')
    w = await show('/stopped?start=release&version=0.54.0', recorded({ act: 'flow_run_active' }))
    await click(w, '[data-testid="release-next"]')
    expect(w.findAll('[data-testid="release-answer"] li')).toHaveLength(1)
    // 哪一种都只提交过一次
    expect(asked.filter((x) => x.startsWith('request_flow_run'))).toHaveLength(2)
  })

  it('失败步骤查看输出：退出码事件按当前语言显示（中英双语）', async () => {
    let w = await show('/step_failed/step_failed-release', recorded({ blankLog: true, exitCode: 1 }))
    await click(w, '[data-output="publish"]')
    expect(w.findAll('.release-line').map((x) => [x.attributes('data-level'), x.text()])).toEqual([['state', '没有成功'], ['exit', '退出码 1']])
    expect(w.get('[data-testid="release-exit-code"]').text()).toBe('退出码 1')
    expect(w.get('[data-testid="release-log"]').text()).not.toContain('还没有输出')

    w = await show('/step_failed/step_failed-release', recorded({ blankLog: true, exitCode: 1 }), 'en-US')
    await click(w, '[data-output="publish"]')
    expect(w.get('[data-testid="release-exit-code"]').text()).toBe('Exit code 1')
    expect(w.get('[data-testid="release-log"]').text()).not.toMatch(/[一-鿿]/)

    // 有脚本输出时退出码也按事件本地化显示
    w = await show('/step_failed/step_failed-release', recorded({ exitCode: 2 }))
    await click(w, '[data-output="publish"]')
    expect(w.get('[data-testid="release-exit-code"]').text()).toBe('退出码 2')
    expect(w.get('[data-testid="release-exit-code"]').attributes('data-level')).toBe('exit')

    w = await show('/step_failed/step_failed-release', recorded({ exitCode: 2 }), 'en-US')
    await click(w, '[data-output="publish"]')
    expect(w.get('[data-testid="release-exit-code"]').text()).toBe('Exit code 2')
  })

})
