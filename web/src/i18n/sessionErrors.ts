// 会话中途与起会话的几类失败文案。relay / daemon 只回码，话由这里按当前语言说：
// 不带 stderr、不露码、不写内部字段（回车发不出去、指定的模型或深度没法生效这几类以前都落到「启动失败」的兜底话上，与事实不符）。
export const sessionErrorsZh = {
  'err.session.turnInProgress': '它还在忙这一轮，等这一轮结束后再发。',
  'err.session.turnMarkUnavailable': '这次没能发出，可以重发。',
  'err.session.inputEncodeFailed': '这段内容发不出去，请改一下再试。',
  'err.session.modelUnsupported': '这个智能体在这台电脑上不能指定模型，请改用它自己的设置。',
  'err.session.effortUnsupported': '这个智能体在这台电脑上不能调思考深度，请改用它自己的设置。',
  'err.session.turnStartFailed': '这次没能发出，请稍后再试。',
  'err.session.codexUpgradeRequired': '需要把这台电脑上的 Codex 升级到 0.161.0 或更新版本，才能打开这个对话。',
  'err.session.permissionDisabled': '这台电脑关掉了审批设置，所选的审批方式用不了。请在电脑设置里改成「默认」后再试。',
  'err.session.permissionInvalid': '这个智能体没有所选的审批方式。请刷新电脑设置后重试。',
  'err.session.permissionUnsupported': '这个智能体用不了所选的审批方式。',
  'err.session.permissionNotAllowed': '这台电脑不允许用这种审批方式。请改选「默认」再试。',
  'err.session.permissionCliUnsupported': '这台电脑上的智能体版本用不了所选的审批方式，请更新后再试。',
  'err.session.permissionTransportUnsupported': '这种对话方式用不了所选的审批方式。',
} as const

export const sessionErrorsEn = {
  'err.session.turnInProgress': "It's still working on this turn. Send again once the turn ends.",
  'err.session.turnMarkUnavailable': "This message couldn't be sent. You can resend it.",
  'err.session.inputEncodeFailed': "This content can't be sent. Change it and try again.",
  'err.session.modelUnsupported': "This agent can't take a chosen model on this computer. Use its own setting instead.",
  'err.session.effortUnsupported': "This agent can't take a chosen thinking depth on this computer. Use its own setting instead.",
  'err.session.turnStartFailed': "This message couldn't be sent. Please try again later.",
  'err.session.codexUpgradeRequired': 'Update Codex on this computer to version 0.161.0 or later to open this conversation.',
  'err.session.permissionDisabled': "Approval settings are turned off on this computer, so the selected approval mode can't be used. Switch it to Default in the computer's settings and try again.",
  'err.session.permissionInvalid': "This agent doesn't have the selected approval mode. Refresh the computer's settings and try again.",
  'err.session.permissionUnsupported': "This agent can't use the selected approval mode.",
  'err.session.permissionNotAllowed': "This computer doesn't allow that approval mode. Choose Default and try again.",
  'err.session.permissionCliUnsupported': "The agent version on this computer can't use the selected approval mode. Update it and try again.",
  'err.session.permissionTransportUnsupported': "This kind of conversation can't use the selected approval mode.",
} as const
