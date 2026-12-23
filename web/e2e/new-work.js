// 开发用夹具：单独挂「新建」输入框与设置里的「使用方式」（控制台 <700px 会整体交给手机应用，真实页面里看不到窄屏）。
// ?c=composer|appearance|sayhi|approval&lang=zh|en&theme=light|dark&prefill=…&machine=…&projects=default|none|many
// ?dsr=ready|no_key|low_balance|not_installed|no_image|unknown|update_required|key_sync_pending|key_not_allowed|key_not_assigned：给 PC-A 的 DeepSeek 灌一份就绪检查结果（配 initMachine=PC-A&initAgent=deepseek；缺省密钥格子 a1）。
// ?dsrWait=1（配 dsr）：不灌结果，检查一直等到页面收到 kite:mock-readiness 事件才按 dsr 的场景回来。
// ?cloud=stopped|starting：多一台云电脑「我的容器」（配 initMachine=CTR-M&initAgent=deepseek；?channel=byok&key=missing 是自带密钥且账号里没有密钥；?quote=none 是已确认过费用）
// ?deepseek=<格子>：PC-A 上多一个 DeepSeek，密钥状态按格子摆（a0-unverified|a0-missing|a0-verified|a0-blocked|a1|a1-update|a1-blocked|a2-<码>|a3|a3-sync），配 initMachine=PC-A&initAgent=deepseek；?oneShot=1 标成一次性形态
// loadPlugins：版本夹具要装的插件（缺省不装，只有核心）。
export async function newWorkFixture(loadPlugins = async () => []) {
  if (!import.meta.env.DEV) throw new Error('Development fixture only')
  window.__KITE_RUNTIME__ = {accountBaseUrl: location.origin}
  const {config} = await import('/src/api/config.ts')
  config.mock = true
  const originalFetch = window.fetch.bind(window)
  window.fetch = (input, options) => {
    const url = new URL(typeof input === 'string' ? input : input.url, location.href)
    if (url.pathname.endsWith('/agent-say-hi')) {
      const windows = ['claude-code', 'codex', 'opencode'].map((vendor) => ({vendor, resetAt: '2099-01-01T00:00:00Z', windowMinutes: 300, observedAt: '2098-12-31T00:00:00Z', nextRunAt: '2099-01-01T01:00:00Z'}))
      return Promise.resolve(new Response(JSON.stringify({schedule: {time: '09:00', timezone: 'UTC'}, policies: [{machineId: 'PC-A', agent: 'opencode', enabled: true}], windows}), {headers: {'Content-Type': 'application/json'}}))
    }
    if (url.pathname.endsWith('/agents/supported')) return Promise.resolve(new Response('[]', {headers: {'Content-Type': 'application/json'}}))
    if (url.origin !== location.origin || url.pathname.startsWith('/api/')) return Promise.resolve(new Response('{}', {status: 503}))
    return originalFetch(input, options)
  }
  const {sdk} = await import('/src/lib/sdk.ts')
  Object.assign(sdk, {ensureAccessToken: async () => 'isolated-new-work-fixture'})
  const {installAuthProvider} = await import('/src/kite-core/auth.ts'); installAuthProvider((await import('/src/lib/sdkAuth.ts')).sdkAuthProvider)
  await import('/src/styles/kite.css')
  await import('/src/styles/workbench.css')
  await import('/src/styles/sessionPolish.css')
  const {createApp, h} = await import('vue')
  const {createPinia} = await import('pinia')
  const {locale} = await import('/src/i18n/index.ts')
  const q = new URLSearchParams(location.search)
  if (q.get('lang')) locale.value = q.get('lang')
  if (q.get('theme')) document.documentElement.dataset.theme = q.get('theme')
  // 版本夹具在这里装上自己的插件（见 new-work-team.html），与 createKiteApp 一样先并文案、再装插槽、再装行为挂点
  const plugins = await loadPlugins()
  if (plugins.length) {
    const {registerMessages} = await import('/src/i18n/index.ts')
    const {installPluginSurfaces} = await import('/src/kite-core/surface.ts')
    const {installPluginHooks} = await import('/src/kite-core/hooks.ts')
    for (const plugin of plugins) if (plugin.messages) registerMessages(plugin.messages)
    installPluginSurfaces(plugins)
    installPluginHooks(plugins)
  }
  const pinia = createPinia()
  const {useFleetStore} = await import('/src/stores/fleet.ts')
  const agent = (name, vendor, installed, extra = {}) => ({name, vendor, installed, state: 'idle', ...extra})
  const sup = (name, vendor, installed, extra = {}) => ({name, vendor, display: name, installed, ...extra})
  const claudeSup = sup('claude', 'claude-code', true, {models: ['claude-opus-5-5', 'claude-sonnet-5-5', 'claude-haiku-5-5'], efforts: ['low', 'medium', 'high', 'xhigh'], defaultEffort: 'high'})
  // ?many=1：Codex 的思考深度满 7 档（连「默认」共 8 档），验选择器只显示当前档
  const codexSup = sup('codex', 'codex', true, {models: ['gpt-6.1-sol', 'gpt-6.1-terra'], efforts: q.get('many') ? ['none', 'minimal', 'low', 'medium', 'high', 'xhigh', 'max'] : ['low', 'medium', 'high'], defaultEffort: 'medium'})
  const ocSup = sup('opencode', 'opencode', true)
  const base = {pending: 0, shellEnabled: true, mentionable: true, supportedAgents: [claudeSup, codexSup, ocSup], agents: [agent('claude', 'claude-code', true), agent('codex', 'codex', true), agent('opencode', 'opencode', true), agent('copilot', 'copilot', false)]}
  // ?deepseek=<格子>：密钥状态是 relay 下发的 agentKey（账号 A0–A3 × 电脑 M0–M3），说法与按钮由网页按格子投影。
  // 密钥状态投影所需的 agentKey 夹具，覆盖四种账号态和四种设备态。
  const KEY_ACTIONS = {
    A0: {canSetup: true, canReplace: false, canStop: false, canManage: false, canRetry: false},
    A1: {canSetup: false, canReplace: true, canStop: true, canManage: false, canRetry: false},
    A2: {canSetup: false, canReplace: true, canStop: true, canManage: true, canRetry: false},
    A3: {canSetup: false, canReplace: false, canStop: true, canManage: false, canRetry: true},
  }
  const keySupportOf = (o = {}) => {
    const state = o.state ?? 'A1'
    const bound = state !== 'A0'
    const keyVersion = {bindingId: 'rb_1', vaultVersion: 7}
    const actions = {...KEY_ACTIONS[state], ...o.actions}
    return {
      account: {state: 'ready'},
      binding: bound ? {active: true, bindingId: keyVersion.bindingId, authSeq: keyVersion.vaultVersion} : {active: false},
      actions: {canSetup: actions.canSetup, canReplace: actions.canReplace, canStop: actions.canStop},
      machines: [],
      agentKey: {
        account: {state, ...(o.code ? {code: o.code} : {}), checkedAt: '2026-11-01T08:00:00Z', ...(bound ? {keyVersion} : {})},
        machines: [{machineId: o.machineId ?? 'PC-A', state: o.machine ?? 'M3', ...(o.local ? {local: o.local} : {})}],
        actions,
      },
    }
  }
  const KEY_CELLS = {
    'a0-unverified': {state: 'A0', local: 'unverified'}, 'a0-missing': {state: 'A0', local: 'missing'}, 'a0-verified': {state: 'A0', local: 'verified'},
    'a0-blocked': {state: 'A0', local: 'missing', actions: {canSetup: false}},
    'a1': {state: 'A1'}, 'a1-update': {state: 'A1', machine: 'M1'}, 'a1-blocked': {state: 'A1', machine: 'M2'},
    'a2-credential_missing': {state: 'A2', code: 'credential_missing'}, 'a2-ai_access_none': {state: 'A2', code: 'ai_access_none'}, 'a2-account_private': {state: 'A2', code: 'account_private'},
    'a2-not_managed': {state: 'A2', code: 'not_managed'}, 'a2-not_connected': {state: 'A2', code: 'not_connected'}, 'a2-not_permitted': {state: 'A2', code: 'not_permitted'},
    'a3': {state: 'A3'},
    'a3-sync': {state: 'A3', code: 'version_conflict', actions: {canManage: true}},
  }
  // 要在灌机群之前置上：之后任何一次现场重查都得先等着。
  if (q.get('dsrWait')) (await import('/src/api/mockReadiness.ts')).mockReadinessCheck.held = true
  const dsCell = KEY_CELLS[q.get('deepseek') ?? (q.get('dsr') ? 'a1' : '')]
  if (dsCell) {
    base.supportedAgents = [...base.supportedAgents, sup('deepseek', 'deepseek-harness', true, {display: 'DeepSeek Harness', models: ['deepseek-v4', 'deepseek-v4-flash'], oneShot: !!q.get('oneShot'), keySupport: keySupportOf({machineId: 'PC-A', ...dsCell})})]
    base.agents = [...base.agents, agent('deepseek', 'deepseek-harness', true, q.get('dsrWait') ? {readiness: true} : {})]
  }
  // ?c=sayhi / approval：电脑上报的能力（自动问候三态：提供 / 明确不提供 / 没说；审批档的叫法由 permissionModeInfo 给）
  if (['sayhi', 'approval'].includes(q.get('c'))) {
    const caps = {
      claude: {permissionModes: ['default', 'acceptEdits', 'bypassPermissions'], autoApproval: 'auto', permissionModeInfo: [{mode: 'acceptEdits', kind: 'accept_edits'}, {mode: 'bypassPermissions', kind: 'allow_all'}], sayHi: {offered: false, reason: 'billing_risk'}, quota: {read: 'yes'}},
      codex: {permissionModes: ['default', 'plan', 'fullAccess'], autoApproval: 'auto', permissionModeInfo: [{mode: 'plan', kind: 'read_only'}, {mode: 'fullAccess', kind: 'allow_all', native: 'Full access'}], sayHi: {offered: true}, quota: {read: 'yes'}},
      opencode: {permissionModes: ['default', 'ask'], autoApproval: 'allow_all', permissionModeInfo: [{mode: 'ask', kind: 'ask'}], quota: {read: 'no', reason: 'no_unified_quota'}},
    }
    base.agents = base.agents.map((a) => ({...a, caps: caps[a.name]}))
  }
  useFleetStore(pinia).applySnapshot({online: 4, running: 0, pending: 0, sessions: [], machines: [
    {...base, id: 'PC-A', hostname: 'pc-a', displayName: q.get('lang') === 'en' ? 'Studio main' : '工作室主力机', online: true, os: 'linux', workspace: '/home/dev/work/kite-platform'},
    {...base, id: 'WIN-1', hostname: 'win-1', online: true, os: 'windows', workspace: 'C:\\Users\\dev\\repo'},
    // ?old=1：BOX-1 的版本太旧、收不到对话消息（relay 在快照里标 deliveryNeedsUpdate）
    {...base, id: 'BOX-1', hostname: 'box-1', online: true, os: 'darwin', workspace: '/Users/dev/proj', shellEnabled: false, ...(q.get('old') ? {deliveryNeedsUpdate: true} : {})},
    {...base, id: 'ENV-1', hostname: 'env-1', online: true, os: 'linux', kind: 'env', workspace: '/srv/env'},
    {...base, id: 'OLD-1', hostname: 'old-1', online: false, os: 'linux', workspace: '/home/use/work'},
  ]})
  const cloud = q.get('cloud')
  if (cloud) {
    const {useWebCapsStore} = await import('/src/stores/webCaps.ts')
    const {useContainersStore} = await import('/src/stores/containers.ts')
    const {mockContainerFeatures} = await import('/src/api/containersMock.ts')
    useWebCapsStore(pinia).apply(mockContainerFeatures)
    const channel = q.get('channel') || 'platform'
    const name = q.get('lang') === 'en' ? 'My container' : '我的容器'
    useContainersStore(pinia).reset([{containerId: 'dc_cloud', name, agent: 'deepseek-harness', channel, purpose: 'interactive', state: cloud === 'starting' ? 'starting' : 'stopped', blocksCharged: 0, machineId: 'CTR-M', savedAt: Date.now() - 3600_000}])
    const deepseek = sup('deepseek', 'deepseek-harness', true, {display: 'DeepSeek Harness', keySupport: q.get('key') === 'missing' ? keySupportOf({state: 'A0', local: 'missing', machine: 'M0', machineId: 'CTR-M'}) : undefined})
    const fleet = useFleetStore(pinia)
    fleet.applySnapshot({online: 4, running: 0, pending: 0, sessions: [], machines: [...fleet.machines,
      {...base, id: 'CTR-M', hostname: 'dc-e9d4cc49-a426', displayName: name, online: false, os: 'linux', workspace: '/home/kite/work', deviceKind: 'container', containerId: 'dc_cloud', power: cloud === 'starting' ? 'starting' : 'off', agents: [], supportedAgents: [deepseek]}]})
    if (q.get('quote') === 'none') {
      const {containerApprovalHook} = await import('/src/kite-core/hooks.ts')
      const proposal = await containerApprovalHook()?.preview('platform')
      if (proposal) await proposal.confirm()
    }
  }
  const dsrScene = q.get('dsr')
  if (dsrScene && !q.get('dsrWait')) {
    const {mockReadiness} = await import('/src/api/mockReadiness.ts')
    const {useAgentReadinessStore} = await import('/src/stores/agentReadiness.ts')
    useAgentReadinessStore(pinia).apply(mockReadiness('PC-A', 'deepseek', dsrScene))
  }
  // ?projects=none：账号里还没有项目（下拉的空态）；many：一批项目，含长名字与已失效的目录；默认用 mock 自带的两个
  const hours = (n) => new Date(Date.now() - n * 3600_000).toISOString()
  const place = (machineId, path, extra = {}) => ({machineId, path, lastUsedAt: hours(2), stale: false, ...extra})
  const projects = q.get('projects')
  if (projects === 'none') sessionStorage.setItem('kite.validation.memoryFacts', '[]')
  else if (projects === 'many') sessionStorage.setItem('kite.validation.memoryFacts', JSON.stringify([
    {id: 'p1', displayName: '云鸢 Kite', workspaces: [place('PC-A', '/home/dev/work/kite'), place('WIN-1', 'C:\\Users\\dev\\kite')]},
    {id: 'p2', displayName: '知更 Robin', workspaces: [place('PC-A', '/home/dev/work/robin')]},
    {id: 'p3', displayName: 'a-very-long-project-name-that-keeps-going-and-going-for-the-ellipsis-check', workspaces: [place('PC-A', '/home/dev/work/long-name')]},
    {id: 'p4', displayName: '只剩离线目录的项目', workspaces: [place('OLD-1', '/home/use/work', {stale: true})]},
  ]))
  else sessionStorage.removeItem('kite.validation.memoryFacts')
  const c = q.get('c') || 'composer'
  let comp
  if (c === 'appearance') {
    comp = (await import('/src/components/settings/SettingsAppearance.vue')).default
  } else if (c === 'sayhi') {
    comp = (await import('/src/components/settings/SettingsSayHi.vue')).default
  } else if (c === 'approval') {
    comp = (await import('/src/components/settings/SettingsApproval.vue')).default
  } else {
    comp = (await import('/src/components/NewWorkComposer.vue')).default
  }
  const props = {}
  if (q.get('prefill')) props.prefill = q.get('prefill')
  if (q.get('machine')) props.preferMachine = q.get('machine')
  if (q.get('initMachine')) props.initialMachineId = q.get('initMachine')
  if (q.get('initAgent')) props.initialAgent = q.get('initAgent')
  // 点「需更新」入口：真实页面会去设备页，夹具里只记下是哪台电脑
  props.onUpdateMachine = (id) => { window.__updateMachine = id }
  // 浮层提示与正式页面同一个宿主（App.vue 也只挂这一个）
  const ToastHost = (await import('/src/components/ToastHost.vue')).default
  const app = createApp({render: () => h('div', {style: 'padding:12px;box-sizing:border-box;min-height:100vh'}, [h(comp, props), h(ToastHost)])})
  app.use(pinia)
  app.mount('#app')
}
