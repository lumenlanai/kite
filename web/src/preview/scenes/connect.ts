// 连接账号：真实的设置弹框打开在「插件」页，换上一批虚构服务的插件。用 ?case= 单看一种（示例数据是整页共用的，不能同时铺开）。
// 名称、步骤、链接、代码都是编的：页面不认得它们，照样要全部显示出来。
// i18n-allow-block: 调试页场景的示例数据，只在开发服务器里存在，生产构建不含
import { defineComponent, getCurrentInstance, h, type PropType } from 'vue'
import { createMemoryHistory, createRouter } from 'vue-router'
import SettingsDialog from '../../components/settings/SettingsDialog.vue'
import OpsCallCard from '../../components/ops/OpsCallCard.vue'
import ToastHost from '../../components/ToastHost.vue'
import { mockConnect, setMockKey, setMockRevoke } from '../../api/connectMock'
import { setMockPlugins } from '../../api/pluginsMock'
import { setMockVault } from '../../api/vaultMock'
import { useSettingsUiStore } from '../../stores/settingsUi'
import { useWebCapsStore } from '../../stores/webCaps'
import type { DecisionView, LocalText } from '../../wire/events'
import type { PluginConnectApp, PluginConnectMethod, PluginConnection, PluginInstallPreview, PluginView } from '../../wire/plugins'
import type { Scene } from '../main'
import { locale, syncHtmlLang } from '../../i18n'

const L = (zh: string, en = zh): LocalText => ({ zh, en })
const inDays = (n: number) => new Date(Date.now() + n * 86400_000).toISOString()

const login: PluginConnectMethod = {
  id: 'login', kind: 'oauth', label: L('用云帆账号授权', 'Authorize with Sailboard'), recipients: [{ kind: 'kite_signs', hosts: ['api.sailboard.example', 'files.sailboard.example'] }],
  scopes: [{ label: L('读写你选中的看板', 'Read and write the boards you pick') }, { label: L('查看团队成员名单', 'View team members') }],
}
const token: PluginConnectMethod = {
  id: 'token', kind: 'secret', label: L('填访问令牌', 'Enter an access token'), recipients: [{ kind: 'kite_signs', hosts: ['api.sailboard.example'] }], checked: true, vaultType: 'sailboard/token',
  fields: [{ key: 'token', label: L('访问令牌', 'Access token'), secret: true }],
}
const guided: PluginConnectMethod = {
  ...token, id: 'key', recipients: [{ kind: 'kite_signs_third_party', hosts: ['api.maple.example'] }], vaultType: 'maple/token',
  help: L('还没有访问令牌？照教程做一次就好。', 'Don’t have a token yet? Follow the guide once and you’re set.'),
  guide: { ways: [
    { title: L('用命令', 'Use a command'), steps: [
      { text: L('打开枫桥的控制台，进「终端」。', 'Open the Maple console and go to Terminal.'), link: { label: L('打开控制台', 'Open the console'), url: 'https://console.maple.example/terminal' } },
      { text: L('运行这段脚本，它会显示一个 <b>令牌</b>。', 'Run this script. It shows a <b>token</b>.'), code: L(Array.from({ length: 12 }, (_, i) => `maplectl step ${i + 1} --name kite`).join('\n')) },
      { text: L('把令牌复制下来。', 'Copy the token.'), link: { label: L('不安全的链接', 'Unsafe link'), url: 'http://plain.maple.example' } },
    ] },
    { title: L('在网页上建', 'Create it on the web'), steps: [{ text: L('进「令牌」，点「新建」，角色选 operator。', 'Go to Tokens, select New and choose the operator role.') }] },
  ] },
}
const plugin = (id: string, name: LocalText, site: LocalText, connect: PluginConnectMethod[], connection: PluginConnection, more: Partial<PluginView> = {}): PluginView => ({
  installId: id, serviceId: `svc_${id}`, kind: 'package', name: id.replace('ad_', ''), displayName: name, description: L('示例插件', 'A sample plugin'), category: 'other', source: 'official', version: '1.0.0', scope: 'user', state: 'active',
  runOn: { kind: 'cloud' }, credentialState: connection.status === 'connected' || connection.status === 'expiring' ? 'ready' : connection.status === 'expired' ? 'expired' : 'needs_binding',
  permissions: { tools: [{ name: 'list_boards', label: L('查看看板', 'View boards'), risk: 'read' }], hosts: ['api.sailboard.example'], runOptions: ['cloud'], connectSite: site, connect },
  policy: { read: 'direct', write: 'direct', cost: 'ask', delete: 'ask', unrated: 'ask' }, cards: [], editable: true, connection, ...more,
})
const NAME = L('看板助手', 'Board helper')
const SITE = L('云帆', 'Sailboard')
const board = (c: PluginConnection, methods = [login, token], more: Partial<PluginView> = {}) => plugin('ad_board', NAME, SITE, methods, c, more)
const none: PluginConnection = { status: 'not_connected' }
const on: PluginConnection = { status: 'connected', methodId: 'login', account: 'lin-demo' }
const keyOn: PluginConnection = { status: 'connected', methodId: 'token', account: 'lin-demo' }
/** 看板助手正在用的那一份密钥：保险箱里的条目与插件上写的是同一份。 */
const KEY = L('云帆访问令牌', 'Sailboard access token')
const keyNamed = (id: string) => ({ id, get name() { return (locale.value === 'en' ? KEY.en : KEY.zh)! } })
const boardUses = [{ installId: 'ad_board', name: NAME }]
const app = (o: Partial<PluginConnectApp>) => ({ ...login, app: { ready: false, canManage: true, ...o } })
const own = app({ redirectUri: 'https://kite.example.com/mcp/oauth/callback/3f9a1c205b7d8e64', consoleUrl: 'https://console.sailboard.example/apps/new', steps: [L('勾选「允许离线使用」。', 'Turn on offline access.')], installPage: L('选好它能访问的看板', 'Pick the boards it can reach') })
const offered: PluginInstallPreview = {
  inspectId: 'ins_board', previewHash: 'ph_board', sha256: '0'.repeat(64), signed: true,
  listing: { name: 'board', displayName: NAME, description: '查看和更新看板', category: 'ops', version: '1.0.0', source: 'official' }, permissions: board(none).permissions,
}
const card = (en = false): DecisionView => ({
  id: 'mx_board', kind: 'ops_call', status: 'pending', question: '', asker: { kind: 'agent', name: 'Claude' }, createdAt: inDays(0), expiresAt: inDays(1),
  opsCall: { callId: 'mx_board', installId: 'ad_board', connectSite: SITE, serviceId: 'svc_board', serviceName: en ? NAME.en! : NAME.zh!, tool: 'connect', toolLabel: '', risk: 'write', status: 'awaiting_confirmation', kind: 'connect', who: { kind: 'agent', name: 'Claude' }, preview: { summary: L('连接你的云帆账号', 'Connect your Sailboard account'), lines: [], previewHash: '' }, createdAt: inDays(0), expiresAt: inDays(1) },
}) as unknown as DecisionView

const OUTCOMES = ['done', 'canceled', 'failed', 'timeout', 'scope_short'] as const
const Frame = defineComponent({
  props: { at: { type: String, default: '/' }, decision: { type: Object as PropType<DecisionView>, default: undefined } },
  setup(props) {
    syncHtmlLang()
    // 预览页没有路由：给设置页一份只在内存里的，深链照常读。
    const history = createMemoryHistory()
    history.replace(props.at)
    getCurrentInstance()!.appContext.app.use(createRouter({ history, routes: [{ path: '/:rest(.*)*', component: { render: () => null } }] }))
    const ui = useSettingsUiStore()
    return () => h('div', [
      props.decision ? h('div', { style: 'width:min(360px,calc(100vw - 48px));height:240px' }, [h(OpsCallCard, { decision: props.decision })]) : null,
      // 替对方网站给出这次授权的结果。
      ...OUTCOMES.map((o) => h('button', { type: 'button', class: 'wb-btn', 'data-testid': `scene-${o}`, onClick: () => void mockConnect.finish('ad_board', o) }, o)),
      ui.present ? h(SettingsDialog) : null,
      h(ToastHost),
    ])
  },
})
const SIGN = '/?plugin=ad_board&open=signin'
type Revoke = Parameters<typeof setMockRevoke>[0]
const show = (list: PluginView[], o: { at?: string; offer?: boolean; vault?: Parameters<typeof setMockVault>[0]; mine?: Parameters<typeof setMockVault>[1]; app?: boolean; revoke?: Revoke; key?: Parameters<typeof setMockKey> } = {}) => ({
  props: { at: o.at ?? SIGN },
  seed: () => {
    setMockPlugins(list, o.offer ? [offered] : [])
    setMockVault(o.vault ?? 'empty', o.mine)
    setMockRevoke(o.revoke ?? 'done')
    setMockKey(...(o.key ?? []))
    Object.assign(useWebCapsStore(), { answered: true, mcpCredentialVault: !!o.app })
    useSettingsUiStore().openAt('plugins')
  },
})
const DETAIL = '/?plugin=ad_board'
const scene: Scene = {
  component: Frame,
  cases: {
    login: show([board(none)]),
    reconnect: show([board(on)]),
    'renew-unknown': show([board({ ...on, status: 'expired', lastOutcome: 'renew_unknown' })]),
    'app-own': show([board(none, [own])]),
    'app-ask-admin': show([board(none, [app({ canManage: false })])]),
    unavailable: show([board(none, [{ ...login, unavailable: 'connect_method_unavailable' }])]),
    'host-update': show([board(none, [{ ...login, unavailable: 'connect_host_update_required' }], { runOn: { kind: 'machine', machineId: 'mc_1', machineName: '工作站' } })], { at: DETAIL }),
    service: show([board(none, [{ ...login, recipients: [{ kind: 'service', hosts: ['mcp.sailboard.example'] }] }])]),
    'per-call': show([board(none, [{ ...token, recipients: [{ kind: 'plugin_per_call', hosts: ['api.sailboard.example'] }] }])]),
    guide: show([plugin('ad_maple', L('枫桥助手', 'Maple helper'), L('枫桥', 'Maple'), [guided], none, { source: 'third_party', publisher: 'maple.example' })], { at: '/?plugin=ad_maple&open=signin' }),
    'keeper-app': show([board(none, [token])], { app: true }),
    account: show([board({ ...on, installPage: { label: L('还要选好它能访问的看板，没选时它看不到任何看板。', 'Pick the boards it can reach. Until you do, it can’t see any.'), url: 'https://sailboard.example/install' } })], { at: DETAIL }),
    'account-kept': show([board(on)], { at: DETAIL, revoke: 'kept' }),
    'account-left': show([board(on)], { at: DETAIL, revoke: 'failed' }),
    'key-vault': show([board({ ...keyOn, vaultItem: keyNamed('v_board') })], { at: DETAIL, vault: 'many', mine: { id: 'v_board', name: KEY, kind: 'secret', site: SITE, status: 'ok', uses: boardUses } }),
    'key-gone': show([board({ ...keyOn, vaultItem: keyNamed('v_gone') })], { at: DETAIL, vault: 'many' }),
    'key-app': show([board(keyOn)], { at: DETAIL, app: true, key: [{ credentialId: 'c_board', name: '云帆团队共用的长名字访问令牌', needsAllow: false }, 3000] }),
    'key-app-down': show([board(keyOn)], { at: DETAIL, app: true }),
    // 以前连好的旧密钥被对方拒绝：连接里没有条目编号，也没有失效原因，按插件去找。
    'key-rejected': show([board({ ...keyOn, status: 'expired' })], { at: DETAIL, vault: 'normal', mine: { id: 'ps_board', name: NAME, kind: 'plugin_secret', site: SITE, status: 'rejected', uses: boardUses } }),
    upgrade: show([board(on, [login], { availableVersion: '1.1.0', availableDiff: { added: [], removed: [], changed: [], credentialsChanged: true, hostsChanged: [], serversChanged: false, widens: true, connectChanged: true } })], { at: '/?plugin=ad_board&open=upgrade' }),
    list: show([
      board(none), plugin('ad_expired', L('文件助手', 'File helper'), L('云帆', 'Sailboard'), [login], { ...on, status: 'expired' }),
      plugin('ad_soon', L('日程助手', 'Calendar helper'), L('云帆', 'Sailboard'), [login], { ...on, status: 'expiring', expiresAt: inDays(5) }), plugin('ad_ok', L('周报助手', 'Digest helper'), SITE, [login], on),
    ], { at: '/?tab=installed' }),
    install: show([], { at: '/', offer: true }),
    card: { props: { decision: card() }, seed: () => { setMockPlugins([board(none)]) } },
  },
}
export default scene
// i18n-allow-block-end
