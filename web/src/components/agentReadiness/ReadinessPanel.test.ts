// @vitest-environment jsdom
import { beforeEach, describe, expect, it } from 'vitest'
import { locale } from '../../i18n'
import { mountPanel, rows } from './readinessPanel.fixture'

// 文案门 + DOM 断言：就绪面板五种状态（缺密钥、余额不足、未安装、看不了图、查不到）。
const INTERNAL = /key_missing|key_sync_pending|key_not_allowed|runtime_guard_unavailable|manage_keytail|quota_exhausted|runtime_missing|check_unavailable|agent_[a-z_]+|session\.|ACP|PTY/

describe('就绪面板', () => {
  beforeEach(() => { locale.value = 'zh' })

  it('全部就绪：什么都不画', () => {
    const w = mountPanel('ready')
    expect(w.find('[data-testid="nwc-readiness"]').exists()).toBe(false)
  })

  it('缺密钥：一行写缺什么，给「去填写密钥」，不带内部码', () => {
    const w = mountPanel('no_key')
    expect(rows(w)).toHaveLength(1)
    expect(rows(w)[0]!.text()).toContain('还没有填 DeepSeek 密钥')
    expect(w.get('[data-testid="nwc-readiness-action"]').text()).toBe('去填写密钥')
    w.get('[data-testid="nwc-readiness-action"]').trigger('click')
    expect(w.emitted('action')![0]![0]).toBe('fill_key')
    expect(w.text()).not.toMatch(INTERNAL)
    for (const [scene, reason, button, action] of [
      ['key_sync_pending', '密钥保管应用里的改动还没同步完成', '在密钥保管应用里管理', 'manage_keytail'],
      ['key_not_allowed', '密钥保管应用不允许云鸢使用保存的密钥', '在密钥保管应用里管理', 'manage_keytail'],
      ['runtime_guard_unavailable', '这台电脑暂时用不了保存的密钥', '重新检查', 'recheck'],
    ] as const) {
      const k = mountPanel(scene)
      expect(rows(k), scene).toHaveLength(1)
      expect(rows(k)[0]!.text()).toContain(reason)
      expect(k.get('[data-testid="nwc-readiness-action"]').text()).toBe(button)
      k.get('[data-testid="nwc-readiness-action"]').trigger('click')
      expect(k.emitted('action')![0]![0]).toBe(action)
      expect(k.text()).not.toMatch(INTERNAL)
    }
  })

  it('余额不足：写出当前余额，按钮去充值', () => {
    const w = mountPanel('low_balance')
    expect(rows(w)[0]!.text()).toContain('DeepSeek 账户余额不足')
    expect(rows(w)[0]!.text()).toContain('当前余额 ¥0.00')
    expect(w.get('[data-testid="nwc-readiness-action"]').text()).toBe('去 DeepSeek 充值')
    w.get('[data-testid="nwc-readiness-action"]').trigger('click')
    expect(w.emitted('action')![0]![0]).toBe('topup')
  })

  it('未安装：一键安装；要先更新云鸢：去更新', () => {
    const a = mountPanel('not_installed')
    expect(a.get('[data-testid="nwc-readiness-action"]').text()).toBe('一键安装')
    const b = mountPanel('update_required')
    expect(b.get('[data-testid="nwc-readiness-action"]').text()).toBe('去更新')
    expect(b.text()).toContain('先更新这台电脑上的云鸢')
  })

  it('带了图而模型看不了图：一句淡提示；可能看不了图：另一句', () => {
    const no = mountPanel('no_image', { model: 'deepseek-flash', hasImages: true })
    expect(no.get('[data-testid="nwc-readiness-image"]').text()).toBe('这个模型看不了图片，带图的消息发不出去')
    const maybe = mountPanel('no_image', { model: 'deepseek-v4-pro', hasImages: true })
    expect(maybe.get('[data-testid="nwc-readiness-image"]').text()).toBe('这个模型可能看不了图片')
    const none = mountPanel('no_image', { model: 'deepseek-flash', hasImages: false })
    expect(none.find('[data-testid="nwc-readiness"]').exists()).toBe(false)
  })

  it('查不到：压成一行提示并给「重新检查」；检查中：一行；一份结果都没拿到：按查不到处理', () => {
    const u = mountPanel('unknown')
    expect(u.get('[data-testid="nwc-readiness-unknown"]').text()).toContain('可以先开始，但可能会失败')
    u.get('[data-testid="nwc-readiness-recheck"]').trigger('click')
    expect(u.emitted('action')![0]![0]).toBe('recheck')
    const c = mountPanel(null, { checking: true })
    expect(c.get('[data-testid="nwc-readiness-checking"]').text()).toContain('正在检查')
    expect(mountPanel(null).find('[data-testid="nwc-readiness-unknown"]').exists()).toBe(true)
  })

  it('英文：整行英文，不混入中文', () => {
    locale.value = 'en'
    for (const scene of ['no_key', 'low_balance', 'not_installed', 'update_required', 'unknown', 'key_sync_pending', 'key_not_allowed', 'runtime_guard_unavailable'] as const) {
      const w = mountPanel(scene)
      expect(w.text(), scene).not.toMatch(/[一-龥]/)
      expect(w.text(), scene).not.toMatch(INTERNAL)
    }
    expect(mountPanel('no_key').get('[data-testid="nwc-readiness-action"]').text()).toBe('Add a key')
    expect(mountPanel('key_sync_pending').get('[data-testid="nwc-readiness-action"]').text()).toBe('Manage in the Key Vault app')
  })
})
