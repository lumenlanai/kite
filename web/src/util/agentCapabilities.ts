// 各家编码智能体的形态差异中，**用户会直接撞上**的那几条（web 侧镜像，与 relay 同口径）。
//
// 目前有一条由 relay 判定、网页只读的：有的智能体是「一次性任务执行」形态——起会话必须带上要做的事，做完就结束，
// 不能在同一个会话里继续聊（relay 在智能体视图里下发 oneShot）。这条边界必须在界面上讲清楚，否则用户会以为是坏了。
// 🔴 网页不留任何自己的名单：是不是一次性形态，只看 relay 说的 oneShot，同一件事只判一次。
//
// 由此还推出一条硬边界：一次性形态的智能体**不能当行动的执行智能体**——它不会交回工作报告，
// 派给它的工单会一直空等。派发侧会明确拒绝，界面也要提前讲明白，不要让人把工单派过去再干等。

/** 这一家在这台电脑上是不是一次性形态（relay 的 oneShot）。没说就是普通对话。 */
export function isOneShotAgent(machine: { supportedAgents?: ReadonlyArray<{ name: string; oneShot?: boolean }> } | null | undefined, agent: string | undefined | null): boolean {
  if (!agent) return false
  return machine?.supportedAgents?.find((a) => a.name === agent)?.oneShot === true
}

// canRunActionWorker：该智能体能不能承接行动里的工单（当执行智能体）。oneShot 取自 relay。
export function canRunActionWorker(target: { oneShot?: boolean }): boolean {
  return target.oneShot !== true
}
