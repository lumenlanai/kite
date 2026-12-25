// 发布步骤与验收环境：请求被拒时说给用户的话，一个码一句。
import { flowCardsEn, flowCardsZh } from './flowCards'

export const flowsZh = {
  ...flowCardsZh,
  'flow.err.invalid': '步骤填写有问题，改好后再保存',
  'flow.err.versionConflict': '步骤刚被改过，请重新打开',
  'flow.err.planStale': '内容有变化，需要重新确认',
  'flow.err.blocked': '现在还不能开始',
  'flow.err.runActive': '这个产品已经有一次正在进行',
  'flow.err.runEnded': '这一次已经结束',
  'flow.err.revConflict': '状态刚刚变了，请再试一次',
  'flow.err.actionNotAllowed': '现在不能做这个操作',
  'flow.err.userOnly': '请本人在网页上操作',
  'flow.err.grantUnavailable': '有连接要由别人批准，不能设为自动',
  'flow.err.notFound': '找不到这项内容',
  'flow.err.unavailable': '这项功能现在用不了',
  'flow.err.keyReused': '这次提交和之前的不一致，请重新发起',
}

export const flowsEn: Record<keyof typeof flowsZh, string> = {
  ...flowCardsEn,
  'flow.err.invalid': 'Some steps have problems. Fix them and save again',
  'flow.err.versionConflict': 'These steps were just changed. Open them again',
  'flow.err.planStale': 'Something changed. Please confirm again',
  'flow.err.blocked': 'Can’t start yet',
  'flow.err.runActive': 'Another run for this product is in progress',
  'flow.err.runEnded': 'This run has already ended',
  'flow.err.revConflict': 'This run just changed. Try again',
  'flow.err.actionNotAllowed': 'You can’t do that right now',
  'flow.err.userOnly': 'Do this yourself on the web',
  'flow.err.grantUnavailable': 'Someone else approves one of these connections, so it can’t run on its own',
  'flow.err.notFound': 'Not found',
  'flow.err.unavailable': 'This isn’t available right now',
  'flow.err.keyReused': 'This doesn’t match what you sent before. Start again',
}
