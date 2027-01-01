// 应用用到的插件与它想看的内容：安装确认、详情、停用与更新前的确认在真实的设置弹框里看；没准备好的那一页在真实的应用页里看。
// i18n-allow-block: 调试页场景的示例数据，只在开发服务器里存在，生产构建不含
import { defineComponent, getCurrentInstance, h, type PropType } from 'vue'
import { createMemoryHistory, createRouter, RouterView } from 'vue-router'
import SettingsDialog from '../../components/settings/SettingsDialog.vue'
import OpsCallCard from '../../components/ops/OpsCallCard.vue'
import AppPermissionDialog from '../../components/plugins/AppPermissionDialog.vue'
import AppPolicyDialog from '../../apps/AppPolicyDialog.vue'
import { useHostOpen } from '../../apps/hostOpen'
import AppHostDialogs from '../../apps/AppHostDialogs.vue'
import ToastHost from '../../components/ToastHost.vue'
import AppHostView from '../../views/AppHostView.vue'
import { setMockPlugins } from '../../api/pluginsMock'
import { syncHtmlLang } from '../../i18n'
import { useAppsStore } from '../../stores/apps'
import { useSettingsUiStore } from '../../stores/settingsUi'
import type { DecisionView, LocalText } from '../../wire/events'
import type { PluginAppPermission, PluginDependency, PluginInstallPreview, PluginView } from '../../wire/plugins'
import type { Scene } from '../main'

const L = (zh: string, en = zh): LocalText => ({ zh, en })
const plugin = (name: string, title: LocalText, more: Partial<PluginView> = {}): PluginView => ({
  installId: `ad_${name}`, kind: 'package', name, displayName: title, description: L('示例插件', 'A sample plugin'), category: 'other', source: 'official', version: '1.0.0', scope: 'user', state: 'active',
  runOn: { kind: 'cloud' }, credentialState: 'none', permissions: { tools: [{ name: 'list_items', label: L('查看条目', 'View items'), risk: 'read' }], hosts: ['api.planner.example'], runOptions: ['cloud'] },
  policy: { read: 'direct', write: 'direct', cost: 'ask', delete: 'ask', unrated: 'ask' }, cards: [], editable: true, ...more,
})
const NAMES = { board: L('看板', 'Boards'), notes: L('笔记', 'Notes'), calendar: L('日历', 'Calendar') }
const dep = (name: keyof typeof NAMES, purpose: LocalText, more: Partial<PluginDependency> = {}): PluginDependency =>
  ({ plugin: name, name: NAMES[name], minVersion: '1.0.0', optional: false, state: 'missing', purpose, ...more })
const deps = [
  dep('board', L('读取和更新任务卡片', 'Read and update task cards')),
  dep('notes', L('把周报写进你的笔记', 'Write the weekly report into your notes')),
  dep('calendar', L('把截止日期放进日历', 'Put due dates on your calendar'), { optional: true }),
]
const asks = (state: PluginAppPermission['state'] = 'pending'): PluginAppPermission[] => [
  { id: 'conversations', name: L('查看关联的对话', 'View linked conversations'), detail: L('只看你或你的智能体关联给它的对话：标题、状态、最近内容和等你处理的事。不能发消息', 'Only conversations you or your agents link to it: titles, status, recent content and what’s waiting for you. It can’t send messages'), state },
  { id: 'action_files', name: L('查看关联会话的文件清单', 'View the file list of linked sessions'), detail: L('只看文件的名称、大小和时间，看不到内容', 'File names, sizes and times only, not their contents'), state },
]
const reach = [{ kind: 'host' as const, host: 'api.planner.example' }, { kind: 'program' as const }, { kind: 'plugin' as const, name: NAMES.notes }]
const PLANNER = L('周计划', 'Weekly planner')
const planner = (more: Partial<PluginView> = {}, list = deps, state?: PluginAppPermission['state']): PluginView => {
  const p = plugin('planner', PLANNER, { app: { views: [{ name: 'main', title: PLANNER }], entry: 'main', navDefault: 'shown', uses: [], opens: '/apps/planner' }, dependencies: list, appState: 'blocked', ...more })
  return { ...p, permissions: { ...p.permissions, app: asks(state), reach } }
}
const offered: PluginInstallPreview = {
  inspectId: 'ins_planner', previewHash: 'ph_planner', sha256: '0'.repeat(64), signed: true,
  listing: { name: 'planner', displayName: PLANNER, description: L('把任务排进一周', 'Plan your week'), category: 'other', version: '1.0.0', source: 'official', app: true, connects: false },
  permissions: planner().permissions, dependencies: deps, plan: deps.map((d) => ({ plugin: d.plugin, action: 'install' as const, optional: d.optional })),
}
const usedBy = [{ installId: 'ad_planner', name: PLANNER, effect: 'blocked' as const }, { installId: 'ad_review', name: L('复盘', 'Review'), effect: 'limited' as const, lostTools: [L('移动卡片', 'Move a card')] }]
const board = (more: Partial<PluginView> = {}) => plugin('board', NAMES.board, { usedBy, ...more })
const card = {
  id: 'mx_planner', kind: 'ops_call', status: 'pending', question: '', asker: { kind: 'agent', name: 'Claude' }, createdAt: new Date().toISOString(),
  opsCall: { callId: 'mx_planner', installId: 'ad_planner', serviceId: 'svc_planner', get serviceName() { return document.documentElement.lang === 'en' ? PLANNER.en : PLANNER.zh }, tool: '', toolLabel: '', risk: 'read', status: 'awaiting_confirmation', kind: 'app_permission', who: { kind: 'agent', name: 'Claude' }, createdAt: new Date().toISOString() },
} as unknown as DecisionView

const Frame = defineComponent({
  props: { at: { type: String, default: '/' }, decision: { type: Object as PropType<DecisionView>, default: undefined }, dialog: Boolean, policy: Boolean, off: Boolean },
  setup(props) {
    syncHtmlLang()
    const history = createMemoryHistory()
    history.replace(props.at)
    getCurrentInstance()!.appContext.app.use(createRouter({ history, routes: [{ path: '/apps/:name/:rest(.*)*', component: AppHostView }, { path: '/:rest(.*)*', component: { render: () => null } }] }))
    const ui = useSettingsUiStore()
    const host = useHostOpen({ app: () => ({ installId: 'ad_planner', name: 'planner', title: PLANNER.zh, firstParty: false }) } as unknown as Parameters<typeof useHostOpen>[0])
    if (props.off) setTimeout(() => host.policyOff('svc_cloud', 'cost'), 300)
    return () => h('div', [
      props.decision ? h('div', { style: 'width:min(420px,calc(100vw - 96px));height:clamp(340px,calc(100dvh - 200px),430px)' }, [h(OpsCallCard, { decision: props.decision })]) : null,
      props.dialog ? h(AppPermissionDialog, { installId: 'ad_planner' }) : null,
      props.policy ? h(AppPolicyDialog, { installId: 'ad_cloud' }) : null,
      props.off ? h(AppHostDialogs, { dialog: host.dialog.value }) : null,
      props.at.startsWith('/apps/') ? h('div', { style: 'position:fixed;inset:0' }, [h(RouterView)]) : null,
      ui.present ? h(SettingsDialog) : null,
      h(ToastHost),
    ])
  },
})
const show = (at: string, list: PluginView[], more: { props?: Record<string, unknown>; settings?: boolean | 'apps'; offer?: PluginInstallPreview; failOnce?: string } = {}) => ({
  props: { at, ...more.props },
  seed: () => {
    setMockPlugins(list, more.offer ? [more.offer] : [], more.failOnce)
    if (more.props?.dialog || more.props?.policy || more.props?.off) useAppsStore().setPlugins(list)
    if (more.settings !== false) useSettingsUiStore().openAt(more.settings === 'apps' ? 'apps' : 'plugins')
  },
})
const cloud = (more: Partial<PluginView> = {}): PluginView => {
  const p = plugin('cloud', L('示例云', 'Sample Cloud'), { category: 'ops', serviceId: 'svc_cloud', ...more })
  const tool = (name: string, risk: 'read' | 'write' | 'cost' | 'delete', label: LocalText) => ({ name, risk, label })
  return { ...p, permissions: { ...p.permissions, tools: [tool('list', 'read', L('查看服务器', 'View servers')), tool('stop', 'write', L('停止服务器', 'Stop servers')), tool('make', 'cost', L('开服务器', 'Create servers')), tool('drop', 'delete', L('释放服务器', 'Release servers'))] } }
}
/** 运维的两项权限，从升级前带过来的。 */
const kept = (): PluginView => {
  const p = planner({}, [])
  return { ...p, permissions: { ...p.permissions, reach: undefined, app: [
    { id: 'ops_view', name: L('查看运维服务', 'View connected services'), detail: L('能看到服务器、域名、账单和操作记录，看不到密钥', 'Sees servers, domains, billing and activity, never keys'), state: 'allowed', fromUpgrade: true },
    { id: 'ops_act', name: L('操作运维服务', 'Make changes in connected services'), detail: L('按你给每个服务设的权限执行；花钱和删除每次都会先问你', 'Follows the permissions you set for each service. Always asks before spending or deleting'), state: 'allowed', fromUpgrade: true },
  ] } }
}
const offer = (o: Partial<PluginInstallPreview>): PluginInstallPreview => ({ ...offered, ...o })
const scene: Scene = {
  component: Frame,
  cases: {
    install: show('/?add=install&plugin=planner', [], { offer: offered, failOnce: 'notes' }),
    'install-first': show('/?add=install&plugin=planner', [board()], {
      offer: offer({
        dependencies: [{ ...deps[0]!, state: 'outdated', installId: 'ad_board', version: '0.9.0' }, { ...deps[1]!, state: 'preparing', installId: 'ad_notes' }, deps[2]!],
        plan: [{ plugin: 'board', action: 'update_first', optional: false }, { plugin: 'calendar', action: 'install', optional: true }], affectedApps: [usedBy[1]!],
      }),
    }),
    detail: show('/?item=ad_planner', [planner({}, deps, 'allowed'), board({ state: 'disabled' }), plugin('notes', NAMES.notes)], { settings: 'apps' }),
    disable: show('/?plugin=ad_board', [board(), planner()]),
    upgrade: show('/?item=ad_planner&open=upgrade', [planner({
      availableVersion: '1.1.0',
      availableDiff: {
        added: [], removed: [], changed: [{ tool: 'list_items', field: 'subject', from: '', to: 'get_item: title' }, { tool: 'list_items', field: 'argumentNames', from: '', to: 'id=编号 / ID' }], credentialsChanged: false, hostsChanged: [], serversChanged: false, widens: true,
        permissionsAdded: [asks()[1]!.name], permissionsRemoved: [L('旧的内容', 'Something older')], dependenciesAdded: [deps[2]!], dependenciesRemoved: [NAMES.notes], affectedApps: [usedBy[1]!],
      },
    })], { settings: 'apps' }),
    blocked: show('/apps/planner', [
      planner({}, [
        ...deps, { ...deps[0]!, plugin: 'files', name: L('文件', 'Files'), state: 'machine_offline', machineName: 'Workstation', installId: 'ad_files' },
        { ...deps[0]!, plugin: 'mail', name: L('邮件', 'Mail'), state: 'tools_missing', missingTools: [L('读取邮件', 'Read mail'), L('发送邮件', 'Send mail')], installId: 'ad_mail' },
        { ...deps[0]!, plugin: 'forms', name: L('表单', 'Forms'), state: 'preparing', installId: 'ad_forms' },
      ]),
      board({ state: 'disabled' }), plugin('notes', NAMES.notes, { connection: { status: 'not_connected' }, credentialState: 'needs_binding' }),
    ], { settings: false }),
    card: show('/', [planner()], { props: { decision: card }, settings: false }),
    dialog: show('/', [planner()], { props: { dialog: true }, settings: false }),
    first: show('/apps/planner', [planner({}, [])], { settings: false }),
    kept: show('/', [kept()], { props: { dialog: true }, settings: false }),
    policy: show('/', [cloud()], { props: { policy: true }, settings: false }),
    'policy-detail': show('/?plugin=ad_cloud', [cloud()]),
    'policy-team': show('/', [cloud({ editable: false, scope: 'team' })], { props: { policy: true }, settings: false }),
    'policy-off': show('/', [cloud({ policy: { read: 'direct', write: 'direct', cost: 'off', delete: 'ask', unrated: 'ask' } })], { props: { off: true }, settings: false }),
  },
}
export default scene
// i18n-allow-block-end
