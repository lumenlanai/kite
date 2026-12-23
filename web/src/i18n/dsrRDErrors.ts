import type { DSRErrorCode } from '../wire/dsrRegistry'
export const dsrRDErrors: Partial<Record<DSRErrorCode, { zh: string; en: string }>> = {
  runtime_missing: { zh: '这台电脑还没装 DeepSeek 需要的组件。', en: 'This computer needs the components for DeepSeek.' },
  runtime_unsupported: { zh: '这台电脑上的 DeepSeek 组件需要更新。', en: 'Update the DeepSeek components on this computer.' },
  runtime_installing: { zh: '正在安装所需组件，请稍候。', en: 'The required components are being installed.' },
  daemon_update_required: { zh: '请升级这台电脑上的云鸢。', en: 'Update Kite on this computer.' },
  client_outdated: { zh: '请升级这台电脑上的云鸢。', en: 'Update Kite on this computer.' },
  key_missing: { zh: '还没有可用的 DeepSeek 密钥。', en: 'No DeepSeek key is available.' },
  key_presence_required: { zh: '需要你在密钥保管应用里确认一次。', en: 'Confirm this request in the Key Vault app.' },
  key_invalid: { zh: 'DeepSeek 不认当前密钥。', en: 'DeepSeek did not accept this key.' },
  quota_exhausted: { zh: 'DeepSeek 账户余额不足，请先充值。', en: 'The DeepSeek balance is insufficient. Add funds to continue.' },
  check_unavailable: { zh: '暂时无法检查，请稍后重试。', en: 'Unable to check right now. Try again later.' },
  catalog_unavailable: { zh: '暂时无法读取可用模型。', en: 'Unable to read the available models right now.' },
  runtime_guard_unavailable: { zh: '这台电脑暂时用不了保存的密钥：请校准这台电脑的系统时间，或重启这台电脑上的云鸢后再检查。', en: "This computer can't use the saved key right now. Correct its system time, or restart Kite on this computer, then check again." },
  key_platform_unsupported: { zh: '这台电脑用不了保存的密钥，请换 Mac 或 Linux 电脑。', en: "Saved keys can't be used on this computer. Use a Mac or Linux computer instead." },
  key_sync_pending: { zh: '密钥保管应用里最近的改动还没同步完成，保存的密钥暂时用不了。', en: "Recent changes in the Key Vault app haven't finished syncing, so the saved key can't be used yet." },
  key_not_allowed: { zh: '密钥保管应用里的设置不允许云鸢使用保存的密钥。', en: "The Key Vault app's settings don't allow Kite to use the saved key." },
}
