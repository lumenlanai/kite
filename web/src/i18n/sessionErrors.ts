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
} as const

export const sessionErrorsEn = {
  'err.session.turnInProgress': "It's still working on this turn. Send again once the turn ends.",
  'err.session.turnMarkUnavailable': "This message couldn't be sent. You can resend it.",
  'err.session.inputEncodeFailed': "This content can't be sent. Change it and try again.",
  'err.session.modelUnsupported': "This agent can't take a chosen model on this computer. Use its own setting instead.",
  'err.session.effortUnsupported': "This agent can't take a chosen thinking depth on this computer. Use its own setting instead.",
  'err.session.turnStartFailed': "This message couldn't be sent. Please try again later.",
  'err.session.codexUpgradeRequired': 'Update Codex on this computer to version 0.161.0 or later to open this conversation.',
} as const
