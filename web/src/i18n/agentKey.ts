// 「在云鸢里填写 / 更换 / 停止使用某家智能体的 API 密钥」的文案（接 API 密钥的智能体共用）。只说用户看得见的结果；英文里不混中文。
// 智能体名写成 {agent} 占位，经 agentKeyWords 换成现有的智能体显示名，不在这里写死任何一家。
// 状态按云鸢给的稳定码查 rows，查不到走 fallback，界面上不出现码本身。
export const agentKeyMessages = {
  zh: {
    // 密钥行按账号与设备状态显示提示。按钮文案在 act 中单独定义。
    rows: {
      offline: '这台电脑离线',
      updateForKey: '需要更新云鸢才能使用保存的密钥',
      machineBlocked: '这台电脑暂时不能使用你保存的密钥',
      platformUnsupported: '这台电脑用不了保存的密钥，请换 Mac 或 Linux 电脑',
      noneNeeded: '一键使用，不需要密钥',
      saved: '已保存 · 电脑开 {agent} 时会用这把密钥',
      noKey: '还没有在密钥保管应用保存 {agent} 密钥',
      localInUse: '使用这台电脑上的 {agent} 设置',
      checking: '暂时查不到保存的密钥，正在自动重试',
      syncPending: '密钥保管应用里最近的改动还没同步完成，保存的密钥暂时用不了',
      credentialMissing: '保存的密钥已不在密钥保管应用里',
      aiAccessNone: '密钥保管应用里不允许智能体使用这把密钥',
      accountPrivate: '密钥保管应用设置为只能在你自己的设备上解开',
      notManaged: '这把密钥需要重新填写一次',
      notConnected: '云鸢和密钥保管应用的连接已断开',
      notPermitted: '密钥保管应用不允许云鸢这样使用这把密钥',
      fallback: '{agent} 暂时不能用',
      // 对话里「没有可用的密钥」那一句失败的下一步：云鸢里填不了时只说去哪里填。
      savedKeyUnavailable: '暂时不能在云鸢里填写，请在这台电脑上的 {agent} 设置里填写',
      // 云鸢自己保存密钥的部署（个人版）：没有保存的密钥时不提密钥保管应用；保存的密钥解不开时说怎么恢复。
      noKeyBuiltin: '还没有保存 {agent} 密钥',
      vaultKeyUnavailable: '无法读取已保存的密钥，请恢复云鸢原来的数据加密设置，或重新填写',
      vaultStorageNeeded: '请先为云鸢配置数据加密',
    },
    // 副句（跟在主句之后、另起一行）。
    hints: {
      alsoAdd: '也可以填写保存的密钥',
      openKeytailOnce: '在密钥保管应用里打开一次保险箱就能恢复',
      vaultStorage: '保存密钥前，需要先为云鸢配置数据库和数据加密',
    },
    // 可选模型：单独一行，不参与密钥行。
    models: {
      loading: '正在读取可选模型…',
      ok: '已读到 {n} 个可选模型',
      failed: '暂时读不到可选模型',
    },
    // 单次启动失败（不改变账号状态）。
    startFail: {
      rateLimited: '刚才启动得太频繁，请 {n} 分钟后再试',
      rateLimitedSoon: '刚才启动得太频繁，请稍后再试',
      keyUnreachable: '暂时取不到保存的密钥，请稍后再试',
      syncPending: '密钥保管应用里最近的改动还没同步完成，请在密钥保管应用里打开一次保险箱后再试',
      keySourceMissing: '暂时不能开 {agent} 对话，请稍后再试',
    },
    act: {
      setup: '填写密钥',
      replace: '更换',
      stop: '停止使用',
      update: '更新云鸢',
      login: '重新登录',
      retry: '重试',
      manage_keytail: '在密钥保管应用里管理',
      refresh_models: '重新读取',
    },
    // 电脑离线时「安装」点不了，旁边写明为什么（与密钥行的说法分开，保持原来的措辞）。
    installOffline: '这台电脑离线了',
    stopped: '已停止使用。正在进行的对话会继续到结束',
    err: {
      fallback: '这一步没有成功，请稍后再试',
      unauthorized: '登录已过期，请重新登录后再试',
      busy: '这把密钥刚刚有变化，请刷新后再看',
      gone: '这一项已经不在了',
    },
    sessionStart: {
      summary: '{agent} 没能开始：没有可用的密钥',
      next: '填写一把 {agent} 密钥后重新开始；也可以在这台电脑上的 {agent} 设置里填写。',
      summaryBound: '{agent} 没能开始：暂时取不到你保存的密钥',
      nextReplace: '稍后重新开始；如果这把密钥已经不能用，可以更换一把。',
      nextBoundBlocked: '稍后重新开始；暂时不能在云鸢里更换，如需更换请在这台电脑上的 {agent} 设置里操作。',
      nextBlocked: '暂时不能在云鸢里填写，请在这台电脑上的 {agent} 设置里填写后重新开始。',
      nextCheck: '请在这台电脑上的 {agent} 设置里确认密钥后重新开始。',
    },
    stopFailed: '暂时没能停止，请稍后再试',
    savedToast: '密钥已保存',
    resendLast: '再发一次刚才那条',
    loginHint: '请在这台电脑上重新登录云鸢，登录后会自动恢复使用。',
    dialogSetup: '填写 {agent} 密钥',
    dialogReplace: '更换 {agent} 密钥',
    // 云鸢自带的填写框（个人版）：值只在这个输入框里，保存后清空。
    fill: {
      label: '{agent} 密钥',
      note: '云鸢会加密保存这把密钥，只在你的电脑上启动 {agent} 时使用。',
      show: '显示',
      hide: '隐藏',
      save: '保存',
      saving: '保存中…',
      cancel: '取消',
      err: {
        invalid: '请检查填写内容',
        denied: '请由账号本人操作',
        storage: '保存密钥前，需要先为云鸢配置数据库和数据加密',
        changed: '密钥已变更，请查看当前状态',
        failed: '暂时没能保存，请稍后再试',
      },
    },
    frameNote: '你账号下的电脑在运行 {agent} 时会使用这把密钥，不再逐次询问。保存后会一直有效，直到你停止使用。',
    resume: '继续使用「{agent} API Key」',
    notice: '「{computer}」开始使用你保存的 {agent} 密钥',
    card: {
      askSetup: '{asker} 请你填写 {agent} 密钥',
      askReplace: '{asker} 请你更换 {agent} 密钥',
      askStop: '{asker} 请你停止使用已保存的 {agent} 密钥',
      stopBodyOne: '这台电脑正在使用这把密钥。停止后它不再使用，正在进行的对话会继续到结束。',
      stopBody: '{n} 台电脑正在使用这把密钥。停止后它们不再使用，正在进行的对话会继续到结束。',
      gotIt: '知道了',
      decline: '暂不填写',
      keep: '继续使用',
      fillDone: '已保存，你账号下的电脑会自动使用这把密钥',
      fillDeclined: '你没有填写，这次请求已取消',
      fillExpired: '这次请求已过期，需要时请智能体再发起',
      fillSuperseded: '密钥已经填写好了，不用再处理',
      stopDone: '已停止使用。正在进行的对话会继续到结束',
      stopDeclined: '你选择了继续使用，这把密钥照常可用',
      stopExpired: '这次请求已过期，这把密钥照常使用',
      stopSuperseded: '这把密钥刚刚有变化，这次没有停止',
      someone: '一位智能体',
    },
  },
  en: {
    rows: {
      offline: 'This computer is offline',
      updateForKey: 'Update Kite to use saved keys',
      machineBlocked: 'This computer cannot use your saved key right now',
      platformUnsupported: 'Saved keys can\'t be used on this computer. Use a Mac or Linux computer instead',
      noneNeeded: 'One-click use — no key needed',
      saved: 'Saved · Computers use this key to start {agent}',
      noKey: 'No {agent} key saved in the Key Vault app',
      localInUse: 'Using {agent} settings on this computer',
      checking: 'Cannot check the saved key right now. Retrying automatically.',
      syncPending: "Recent changes in the Key Vault app haven't finished syncing, so the saved key can't be used yet",
      credentialMissing: 'The saved key is no longer in the Key Vault app',
      aiAccessNone: 'The Key Vault app does not allow agents to use this key',
      accountPrivate: 'The Key Vault app is set to unlock only on your own devices',
      notManaged: 'Enter this key again',
      notConnected: 'Kite is disconnected from the Key Vault app',
      notPermitted: 'The Key Vault app does not allow Kite to use this key this way',
      fallback: "{agent} isn't available right now",
      savedKeyUnavailable: "You can't add a key in Kite right now. Add it in {agent}'s settings on this computer",
      noKeyBuiltin: 'No {agent} key saved',
      vaultKeyUnavailable: "Can't read the saved key. Restore Kite's original data encryption settings, or enter the key again",
      vaultStorageNeeded: 'Set up data encryption for Kite first',
    },
    hints: {
      alsoAdd: 'You can also add a saved key',
      openKeytailOnce: 'Open your vault in the Key Vault app once to fix this',
      vaultStorage: 'Set up a database and data encryption for Kite before saving a key',
    },
    models: {
      loading: 'Loading models…',
      ok: '{n} models available',
      failed: "Can't load models right now",
    },
    startFail: {
      rateLimited: 'Too many starts. Try again in {n} minutes.',
      rateLimitedSoon: 'Too many starts. Try again in a moment.',
      keyUnreachable: 'Cannot retrieve the saved key right now. Try again later.',
      syncPending: "Recent changes in the Key Vault app haven't finished syncing. Open your vault in the Key Vault app once, then try again",
      keySourceMissing: 'Cannot start a {agent} conversation right now. Try again later.',
    },
    act: {
      setup: 'Add key',
      replace: 'Replace',
      stop: 'Stop using',
      update: 'Update Kite',
      login: 'Sign in again',
      retry: 'Retry',
      manage_keytail: 'Manage in the Key Vault app',
      refresh_models: 'Reload',
    },
    installOffline: 'This computer is offline',
    stopped: 'Stopped. Conversations in progress continue until they end',
    err: {
      fallback: "That didn't work. Please try again in a moment",
      unauthorized: 'Your sign-in expired. Sign in again and retry',
      busy: 'This key just changed. Refresh and look again',
      gone: "This item isn't there anymore",
    },
    sessionStart: {
      summary: "{agent} couldn't start: no key available",
      next: "Add a {agent} key and start again. You can also add it in {agent}'s settings on this computer.",
      summaryBound: "{agent} couldn't start: your saved key can't be reached right now",
      nextReplace: 'Try again in a moment. If this key no longer works, you can replace it.',
      nextBoundBlocked: "Try again in a moment. You can't replace the key in Kite right now. To change it, use {agent}'s settings on this computer.",
      nextBlocked: "You can't add a key in Kite right now. Add it in {agent}'s settings on this computer, then start again.",
      nextCheck: "Check the key in {agent}'s settings on this computer, then start again.",
    },
    stopFailed: "Couldn't stop yet. Try again in a moment",
    savedToast: 'Key saved',
    resendLast: 'Send that message again',
    loginHint: 'Sign in to Kite again on this computer. It will resume on its own afterwards.',
    dialogSetup: 'Add {agent} key',
    dialogReplace: 'Replace {agent} key',
    fill: {
      label: '{agent} key',
      note: 'Kite stores this key encrypted and only uses it to start {agent} on your computers.',
      show: 'Show',
      hide: 'Hide',
      save: 'Save',
      saving: 'Saving…',
      cancel: 'Cancel',
      err: {
        invalid: 'Check what you entered',
        denied: 'Only the account owner can do this',
        storage: 'Set up a database and data encryption for Kite before saving a key',
        changed: 'The key changed. Check its current status',
        failed: "Couldn't save right now. Try again later",
      },
    },
    frameNote: 'Computers on your account use this key when they run {agent}, without asking each time. Stays in effect until you stop using it.',
    resume: 'Keep using "{agent} API Key"',
    notice: '"{computer}" started using your saved {agent} key',
    card: {
      askSetup: '{asker} asks you to add a {agent} key',
      askReplace: '{asker} asks you to replace the {agent} key',
      askStop: '{asker} asks you to stop using the saved {agent} key',
      stopBodyOne: 'One computer is using this key. After you stop, it no longer will; conversations in progress continue until they end.',
      stopBody: '{n} computers are using this key. After you stop, they no longer will; conversations in progress continue until they end.',
      gotIt: 'Got it',
      decline: 'Not now',
      keep: 'Keep using',
      fillDone: 'Saved. Computers on your account will use this key automatically',
      fillDeclined: 'You skipped this, so the request was cancelled',
      fillExpired: 'This request expired. Ask again when you need it',
      fillSuperseded: 'A key has already been added, nothing more to do',
      stopDone: 'Stopped. Conversations in progress continue until they end',
      stopDeclined: 'You chose to keep using it, so the key stays available',
      stopExpired: 'This request expired, so the key stays in use',
      stopSuperseded: 'The key just changed, so nothing was stopped',
      someone: 'An agent',
    },
  },
} as const

export type AgentKeyMessages = (typeof agentKeyMessages)['zh']

const resolved = new Map<string, AgentKeyMessages>()

/** 只给 setTableText 用：版本插件改写了这张表的词条后，清掉已换好智能体名的副本。 */
export function resetAgentKeyWordsCache(): void {
  resolved.clear()
}

function fill(node: unknown, agent: string): unknown {
  if (typeof node === 'string') return node.split('{agent}').join(agent)
  if (node && typeof node === 'object') return Object.fromEntries(Object.entries(node).map(([k, v]) => [k, fill(v, agent)]))
  return node
}

/**
 * 这一套文案换上智能体的显示名。{n}、{asker}、{computer} 这类其它占位原样留给调用方填。
 * agent 传现有的智能体显示名（supportedAgents[].display，经 agentKeyDisplay 取），不在这里维护名单。
 */
export function agentKeyWords(lang: keyof typeof agentKeyMessages, agent: string): AgentKeyMessages {
  const key = `${lang}\u0000${agent}`
  let words = resolved.get(key)
  if (!words) {
    words = fill(agentKeyMessages[lang], agent) as AgentKeyMessages
    resolved.set(key, words)
  }
  return words
}

/**
 * 密钥文案里该叫这家智能体什么：取 relay 下发的显示名（supportedAgents[].display，登记在 util/agentDisplay）。
 * 显示名里的「Harness」是产品形态后缀，不是品牌名，文案里一直只叫品牌名，这里去掉；
 * 其余显示名原样使用。还没收到这家的显示名（尚未收到机群快照）时退回智能体编号。
 */
export function agentKeyDisplay(display: string | undefined, agentId: string): string {
  const d = display?.trim()
  if (!d) return agentId
  return d.replace(/\s+Harness$/i, '') || d
}
