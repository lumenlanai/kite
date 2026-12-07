// 成员有动静时，提醒派它的主持。只说用户看得见的结果，不讲怎么实现。
export const dispatcherNoticeMessages = {
  zh: {
    label: '做完后提醒主持',
    on: '开',
    off: '关',
    saveError: '没有改成，请重试。',
    states: {
      watching: '主持正在等它，有动静会直接交给主持。',
      watched: '主持已经看到了这次动静。',
      delivered: '已提醒主持',
      queued: '等主持手头这轮做完就提醒。',
      outdated: '主持所在的电脑更新云鸢后才能提醒。',
      offline: '主持已不在线，这次没有提醒。',
      expired: '等得太久，这次不再提醒。',
      failed: '这次提醒可能没送进去，请看一眼主持。',
      off: '已关闭：不会打扰主持。',
      idle: '它做完一轮、停下等人或结束时，若主持没在等它，会在主持空闲时提醒一句。',
    },
  },
  en: {
    label: 'Alert the host',
    on: 'On',
    off: 'Off',
    saveError: 'Could not change it. Please retry.',
    states: {
      watching: 'The host is waiting for it; activity goes straight there.',
      watched: 'The host has already seen this activity.',
      delivered: 'Host alerted',
      queued: 'Will alert the host once its current turn is done.',
      outdated: 'Kite on the computer running the host needs an update before it can send alerts.',
      offline: 'The host is offline, so no alert was sent.',
      expired: 'Waited too long, so this alert was dropped.',
      failed: 'This alert may not have gone through. Please check the host.',
      off: 'Off: the host will not be interrupted.',
      idle: 'When it finishes a turn, stops for someone or ends, and the host is not waiting for it, a short alert is sent once the host is idle.',
    },
  },
} as const

export type DispatcherNoticeState = keyof (typeof dispatcherNoticeMessages)['zh']['states']
