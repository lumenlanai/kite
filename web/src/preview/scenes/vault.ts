// 保险箱：设置页的几种状态，加上连接账号时的那一块。用 ?case= 单看一种（示例数据与「装了密钥保管应用」是整页共用的，不能同时铺开）。
// i18n-allow-block: 调试页场景的示例数据，只在开发服务器里存在，生产构建不含
import { defineComponent, getCurrentInstance, h, ref, type PropType } from 'vue'
import { createMemoryHistory, createRouter } from 'vue-router'
import SettingsVault from '../../components/settings/SettingsVault.vue'
import VaultConnect from '../../components/vault/VaultConnect.vue'
import PluginConnect from '../../components/plugins/PluginConnect.vue'
import AddConnectionDialog from '../../components/ops/AddConnectionDialog.vue'
import ToastHost from '../../components/ToastHost.vue'
import { opsApi } from '../../api/ops'
import { setMockVault } from '../../api/vaultMock'
import { syncHtmlLang } from '../../i18n'
import { useWebCapsStore } from '../../stores/webCaps'
import type { Scene } from '../main'
import type { OpsCatalogEntry } from '../../wire/events'
import type { PluginConnectMethod, PluginConnection, PluginView } from '../../wire/plugins'

const token: PluginConnectMethod = {
  id: 'token', kind: 'secret', label: { zh: '填访问令牌', en: 'Enter an access token' }, recipients: [{ kind: 'kite_signs', hosts: ['api.github.com'] }],
  fields: [{ key: 'token', label: { zh: '访问令牌', en: 'Access token' }, secret: true }], vaultType: 'github/token', checked: true,
}
const plugin = (connection: PluginConnection): PluginView => ({
  installId: 'ad_weekly', serviceId: 'svc_weekly', kind: 'package', name: 'issue-weekly', displayName: { zh: '议题周报', en: 'Issue digest' }, description: { zh: '', en: '' }, category: 'other', source: 'official',
  scope: 'user', state: 'active', runOn: { kind: 'cloud' }, credentialState: 'needs_binding', permissions: { tools: [], hosts: [], runOptions: [], connectSite: { zh: 'GitHub', en: 'GitHub' }, connect: [token] }, cards: [], editable: false, connection,
}) as PluginView

const pair = {
  id: 'cloud_a', name: { zh: '阿里云', en: 'Alibaba Cloud' }, blurb: { zh: '', en: '' }, help: { zh: '在对方控制台新建一个只给这里用的子账号。', en: 'Create a sub-account in the console just for this.' }, source: 'kite', tools: [], capabilities: [],
  fields: [{ key: 'access_key_id', label: { zh: 'AccessKey ID', en: 'AccessKey ID' }, secret: false }, { key: 'access_key_secret', label: { zh: 'AccessKey Secret', en: 'AccessKey Secret' }, secret: true }],
} as unknown as OpsCatalogEntry
/** 录入区块在产品里的另外两处：插件的登录页、运维的「添加连接」。 */
const Used = defineComponent({
  props: { at: { type: String as PropType<'signin' | 'ops'>, required: true } },
  setup: (props) => () => props.at === 'ops'
    ? h('div', [h(AddConnectionDialog, { preset: pair.id }), h(ToastHost)])
    : h('div', { style: 'width:min(760px,calc(100vw - 48px));container-type:inline-size;background:var(--paper)' }, [h(PluginConnect, { plugin: plugin({ status: 'not_connected' }) }), h(ToastHost)]),
})
/** 保险箱页会读地址里的参数；预览页不装路由，这里给一个只在内存里的。 */
const useRoutes = () => { getCurrentInstance()!.appContext.app.use(createRouter({ history: createMemoryHistory(), routes: [{ path: '/:rest(.*)*', component: { render: () => null } }] })) }
const Pick = defineComponent({ props: { at: { type: String as PropType<'signin' | 'ops'>, default: undefined } }, setup: (props, { attrs }) => { syncHtmlLang(); useRoutes(); return () => (props.at ? h(Used, { at: props.at }) : h(Frame, attrs)) } })
const Frame = defineComponent({
  props: { page: Boolean, method: { type: Object as PropType<PluginConnectMethod>, default: undefined }, connection: { type: Object as PropType<PluginConnection>, default: () => ({ status: 'not_connected' }) } },
  setup(props) {
    const block = ref<InstanceType<typeof VaultConnect> | null>(null)
    return () => h('div', { style: `width:min(760px,calc(100vw - 48px));container-type:inline-size;background:var(--paper);${props.page ? 'height:600px' : ''}` }, [
      props.page ? h(SettingsVault) : h(VaultConnect, { ref: block, plugin: plugin(props.connection), method: props.method ?? token, busy: false }),
      // 替连接页演示「对方不认」。
      props.page ? null : h('button', { type: 'button', class: 'wb-btn', style: 'margin-top:12px', 'data-testid': 'scene-reject', onClick: () => block.value?.fail('connect_credential_rejected') }, '演示：对方不认'),
      h(ToastHost),
    ])
  },
})
const seed = (mode: Parameters<typeof setMockVault>[0], app = false) => () => { setMockVault(mode); useWebCapsStore().mcpCredentialVault = app }
const scene: Scene = {
  component: Pick,
  cases: {
    list: { props: { page: true }, seed: seed('normal') },
    many: { props: { page: true }, seed: seed('many') },
    empty: { props: { page: true }, seed: seed('empty') },
    error: { props: { page: true }, seed: seed('error') },
    signin: { props: { at: 'signin' }, seed: seed('many') },
    'signin-new': { props: { at: 'signin' }, seed: seed('empty') },
    ops: { props: { at: 'ops' }, seed: () => { seed('normal')(); opsApi.service = async () => ({ ...pair, version: '1.0.0', previewHash: 'ph_pair' }) } },
    connect: { props: {}, seed: seed('many') },
    'connect-new': { props: {}, seed: seed('empty') },
    'connect-unchecked': { props: { method: { ...token, checked: false } }, seed: seed('empty') },
    'keytail-open': { props: {}, seed: seed('empty', true) },
    'keytail-current': { props: { connection: { status: 'connected', methodId: 'token', account: 'lin-dev' } }, seed: seed('empty', true) },
  },
}
export default scene
// i18n-allow-block-end
