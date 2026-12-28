import { describe, expect, it } from 'vitest'
import { mount } from '@vue/test-utils'
import { locale } from '../../i18n'
import { agentKeyWords } from '../../i18n/agentKey'
import type { AgentKeySupport } from '../../wire/events'
import { dsrFailureView, hostedFailureCode } from '../../util/dsrFailure'
import AgentKeyNote from './AgentKeyNote.vue'
import { modelsOf, projectKey, startFailureOf } from './agentKeyRows'

// 密钥保管应用里最近的改动还没同步完成（A3.version_conflict）：四种电脑状态下机器行怎么说、给什么按钮，启动失败那一句，中英各一遍、界面不出现码。
const support = (machine: 'M0' | 'M1' | 'M2' | 'M3'): AgentKeySupport => ({
  account: { state: 'A3', code: 'version_conflict', checkedAt: '2026-11-18T00:00:00Z' },
  machines: [{ machineId: 'm1', state: machine }],
  actions: { canSetup: false, canReplace: false, canStop: true, canManage: true, canRetry: true },
})

describe('密钥行：保存的密钥暂时用不了', () => {
  it('守狸改动未同步（四种电脑状态 × 中英），以及云鸢自己保存的密钥解不开、部署还没配好保存的条件：整句、按钮、不露码', () => {
    const words = { zh: agentKeyWords('zh', 'DeepSeek'), en: agentKeyWords('en', 'DeepSeek') }
    const off = projectKey(support('M0'), 'm1')
    expect([off.text, off.canStart]).toEqual(['offline', false])
    const old = projectKey(support('M1'), 'm1')
    expect([old.text, old.actions]).toEqual(['updateForKey', ['update', 'stop']])
    // 这类电脑用不了保存的密钥（Windows）：不说更新、不给更新按钮
    const win = projectKey({ ...support('M2'), machines: [{ machineId: 'm1', state: 'M2', code: 'key_platform_unsupported' }] }, 'm1')
    expect([win.text, win.actions, win.canStart]).toEqual(['platformUnsupported', ['stop'], false])
    expect(words.zh.rows.platformUnsupported).toBe('这台电脑用不了保存的密钥，请换 Mac 或 Linux 电脑')
    expect(words.en.rows.platformUnsupported).toBe("Saved keys can't be used on this computer. Use a Mac or Linux computer instead")
    for (const m of ['M2', 'M3'] as const) {
      const v = projectKey(support(m), 'm1')
      expect([v.text, v.hint, v.tone, v.canStart, v.actions], m).toEqual(['syncPending', 'openKeytailOnce', 'warn', false, ['manage_keytail', 'retry', 'stop']])
      expect(words.zh.rows.syncPending).toBe('密钥保管应用里最近的改动还没同步完成，保存的密钥暂时用不了')
      expect(words.zh.hints.openKeytailOnce).toBe('在密钥保管应用里打开一次保险箱就能恢复')
      expect(words.en.rows.syncPending).toBe("Recent changes in the Key Vault app haven't finished syncing, so the saved key can't be used yet")
      expect(words.en.hints.openKeytailOnce).toBe('Open your vault in the Key Vault app once to fix this')
    }
    const f = startFailureOf('version_conflict')
    expect(f).toEqual({ text: 'syncPending' })
    expect(words.zh.startFail.syncPending).toBe('密钥保管应用里最近的改动还没同步完成，请在密钥保管应用里打开一次保险箱后再试')
    expect(words.en.startFail.syncPending).toBe("Recent changes in the Key Vault app haven't finished syncing. Open your vault in the Key Vault app once, then try again")
    for (const w of [words.zh.rows.syncPending, words.zh.hints.openKeytailOnce, words.en.rows.syncPending, words.en.startFail.syncPending]) expect(w).not.toMatch(/version_conflict|sync_pending|syncPending/)

    // 解不开：说怎么恢复，给重新填写与停止使用
    const account = (state: 'A0' | 'A2', code: string, canSetup: boolean): AgentKeySupport => ({
      account: { state, code, checkedAt: '2026-11-30T00:00:00Z' },
      machines: [{ machineId: 'm1', state: 'M3' }],
      actions: { canSetup, canReplace: true, canStop: true, canManage: false, canRetry: false },
    })
    const lost = projectKey(account('A2', 'vault_key_unavailable', false), 'm1')
    expect([lost.text, lost.actions, lost.canStart]).toEqual(['vaultKeyUnavailable', ['replace', 'stop'], false])
    expect(words.zh.rows.vaultKeyUnavailable).toBe('无法读取已保存的密钥，请恢复云鸢原来的数据加密设置，或重新填写')
    expect(words.en.rows.vaultKeyUnavailable).toBe("Can't read the saved key. Restore Kite's original data encryption settings, or enter the key again")
    // 保存过密钥、这次启动缺数据加密配置：说先配加密，只给停止使用（服务端也只给停止）
    const locked = projectKey(account('A2', 'vault_storage_unconfigured', false), 'm1')
    expect([locked.text, locked.actions, locked.canStart, words.zh.rows.vaultStorageNeeded, words.en.rows.vaultStorageNeeded]).toEqual(['vaultStorageNeeded', ['stop'], false, '请先为云鸢配置数据加密', 'Set up data encryption for Kite first'])
    // 没配好保存的条件：主句照本机事实，副句说先配什么；服务端不给填写，就没有按钮
    const bare = projectKey(account('A0', 'vault_storage_unconfigured', false), 'm1')
    expect([bare.text, bare.hint, bare.actions, bare.canStart]).toEqual(['noKey', 'vaultStorage', [], true])
    expect([words.zh.hints.vaultStorage, words.en.hints.vaultStorage]).toEqual(['保存密钥前，需要先为云鸢配置数据库和数据加密', 'Set up a database and data encryption for Kite before saving a key'])
    for (const w of [words.zh.rows.vaultKeyUnavailable, words.en.rows.vaultKeyUnavailable, words.zh.hints.vaultStorage, words.en.hints.vaultStorage]) expect(w).not.toMatch(/vault_|Keytail|守狸/)
  })
})

describe('可选模型读不到时的提示', () => {
  it('组件需更新 / 正在安装按运行环境原因说清，不再只说笼统的读不到，中英都不露码', () => {
    const priorLocale = locale.value
    const ready: AgentKeySupport = {
      account: { state: 'A1', checkedAt: '2026-12-01T00:00:00Z', keyVersion: { bindingId: 'rb_1', vaultVersion: 1 } },
      machines: [{ machineId: 'm1', state: 'M3' }],
      actions: { canSetup: false, canReplace: true, canStop: true, canManage: false, canRetry: false },
    }
    const view = projectKey(ready, 'm1')
    for (const [reason, zh, en] of [
      ['runtime_unsupported', '这台电脑上的 DeepSeek 组件需要更新。', 'Update the DeepSeek components on this computer.'],
      ['runtime_installing', '正在安装所需组件，请稍候。', 'The required components are being installed.'],
    ] as const) {
      const models = modelsOf({ models: [], modelsReadState: 'failed', modelsReadReason: reason })
      expect(models).toEqual({ state: 'failed', reason })
      locale.value = 'zh'
      const zhNote = mount(AgentKeyNote, { props: { agent: 'DeepSeek', view, models } })
      expect(zhNote.get('[data-testid="agent-key-models"]').text()).toContain(zh)
      expect(zhNote.get('[data-testid="agent-key-models"]').text()).not.toContain('暂时读不到可选模型')
      expect(zhNote.text()).not.toContain(reason)
      zhNote.unmount()
      locale.value = 'en'
      const enNote = mount(AgentKeyNote, { props: { agent: 'DeepSeek', view, models } })
      expect(enNote.get('[data-testid="agent-key-models"]').text()).toContain(en)
      expect(enNote.get('[data-testid="agent-key-models"]').text()).not.toContain("Can't load models right now")
      expect(enNote.text()).not.toContain(reason)
      enNote.unmount()
    }
    locale.value = 'zh'
    const fallback = mount(AgentKeyNote, { props: { agent: 'DeepSeek', view, models: modelsOf({ models: [], modelsReadState: 'failed', modelsReadReason: 'catalog_unavailable' }) } })
    expect(fallback.get('[data-testid="agent-key-models"]').text()).toContain('暂时读不到可选模型')
    fallback.unmount()
    locale.value = priorLocale
  })
})

describe('一键使用的云电脑不出现密钥', () => {
  it('密钥行写「一键使用，不需要密钥」且没有按钮；缺密钥与通道不可用都说「托管服务这次没连上模型」，只给再发一次', () => {
    const v = projectKey(undefined, 'm1', { code: 'none_needed' })
    expect([v.text, v.actions, v.canStart]).toEqual(['noneNeeded', [], true])
    expect(agentKeyWords('zh', 'DeepSeek').rows.noneNeeded).toBe('一键使用，不需要密钥')
    expect(agentKeyWords('en', 'DeepSeek').rows.noneNeeded).toBe('One-click use — no key needed')
    for (const code of ['key_missing', 'container_channel_unavailable']) {
      const f = dsrFailureView(hostedFailureCode(code, true), 'zh')
      expect([f.reason, f.next, f.action]).toEqual(['托管服务这次没连上模型', '稍后再发一次', 'resend'])
      expect(dsrFailureView(hostedFailureCode(code, true), 'en').reason).toBe("The hosted service couldn't reach the model")
    }
    expect(hostedFailureCode('key_missing', false)).toBe('key_missing')
  })
})
