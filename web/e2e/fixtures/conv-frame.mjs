export function measureConvFrame(page) {
  // 对话页骨架（与群聊页共用 convFrame.css）：整页不滚、消息区自己滚且停在最新一条；右栏与对话区并排，不掉到下方。
  return page.evaluate(() => {
    const r = (sel) => { const e = document.querySelector(sel); if (!e) return null; const b = e.getBoundingClientRect(); return { l: b.left, t: b.top, r: b.right, b: b.bottom } }
    const sc = document.querySelector('[data-testid="chat-view"] .chv-scroll')
    return { page: document.scrollingElement.scrollHeight - innerHeight, gap: sc ? sc.scrollHeight - sc.clientHeight - sc.scrollTop : null, vh: innerHeight, vw: innerWidth, term: r('[data-testid="conv-terminal"]'), aside: r('.conv-aside'), composer: r('[data-testid="chat-composer"]') }
  })
}

export function checkConvFrame(frame, tag, vp, check) {
  check(frame.page <= 1, `${tag}: 对话页整页多出 ${frame.page}px 可滚动，消息区没有被骨架约束住`)
  check(frame.gap !== null && frame.gap <= 2, `${tag}: 对话页首屏没有停在最新一条（离底 ${frame.gap}px）`)
  check(!!frame.term && !!frame.aside && Math.abs(frame.aside.t - frame.term.t) <= 1 && frame.aside.b <= frame.vh + 1 && frame.aside.r <= frame.vw + 1, `${tag}: 对话页右栏没有与对话区并排 ${JSON.stringify(frame)}`)
  check(!!frame.composer && frame.composer.b <= frame.vh + 1 && frame.composer.t >= 0, `${tag}: 对话页输入框（及其上方弹出的卡片）不在视口内 ${JSON.stringify(frame.composer)}`)
  if (vp.width >= 1440) check(!!frame.term && !!frame.aside && frame.aside.l >= frame.term.r - 1, `${tag}: 宽屏下右栏压到了对话区上 ${JSON.stringify(frame)}`)
}
