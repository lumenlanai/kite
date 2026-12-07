// 结局卡里的收尾记录是 Markdown：首屏放「开头那一段」，其余点开看。
// 开头的标题要跟着它后面的正文一起放首屏——只露出一行「## 做了什么」没有意义，也别让标题单独成「第一段」。
export function splitSummaryPreview(text: string): { first: string; more: string } {
  const blocks = text.trim().split(/\n\s*\n/).map((b) => b.trim()).filter(Boolean)
  const isHeading = (b: string) => /^#{1,6}\s/.test(b) && !b.includes('\n')
  let cut = 0
  while (cut < blocks.length && isHeading(blocks[cut])) cut++
  const end = Math.min(blocks.length, cut + 1)
  return { first: blocks.slice(0, end).join('\n\n'), more: blocks.slice(end).join('\n\n') }
}
