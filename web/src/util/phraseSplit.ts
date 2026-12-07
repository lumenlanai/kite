// 中文按词（短语）断行用：把文字切成「不可拆的词」与「可自由断的其余部分」。
// 浏览器对中文默认逐字断行，会把「连接」拆在两行；词内不允许断，词与词之间仍可断。
export interface PhrasePart {
  text: string
  /** true：整词不可拆（渲染成 nowrap）；false：原样输出，断行交给浏览器 */
  keep: boolean
}

const HAN = /\p{Script=Han}/u

// 工程的 TS lib 目标没带 Intl.Segmenter 的类型，只声明用到的那一小块。
interface WordSegmenter {
  segment(text: string): Iterable<{ segment: string; isWordLike?: boolean }>
}
type SegmenterCtor = new (locale: string, options: { granularity: 'word' }) => WordSegmenter
let segmenter: WordSegmenter | null | undefined

function getSegmenter(): WordSegmenter | null {
  if (segmenter === undefined) {
    try {
      const Ctor = (Intl as unknown as { Segmenter?: SegmenterCtor }).Segmenter
      segmenter = Ctor ? new Ctor('zh-Hans', { granularity: 'word' }) : null
    } catch {
      segmenter = null
    }
  }
  return segmenter
}

/**
 * 分词器认不全、但绝不能拆开的词：产品名、品类名与界面里的常用名词。
 * 例：Intl.Segmenter 把「云鸢」切成「云」「鸢」两个单字，按词断行就护不住它。视觉门用同一份词表判词中断行。
 */
// i18n-allow-block: 中文断行的不可拆词表，是排版词典不是界面文案；英文界面不会显示它们，几何门读同一份
export const KEEP_WORDS = ['MCP 服务', '云鸢', '智能体', '保险箱', '电脑', '令牌', '密钥', '账号', '绑定']
// i18n-allow-block-end
const KEEP_RE = new RegExp(`(${KEEP_WORDS.map((w) => w.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')).join('|')})`)

export function splitPhrases(text: string): PhrasePart[] {
  const seg = getSegmenter()
  // 没有中文、或浏览器不支持分词：整段原样，行为与以前一致。
  if (!seg || !HAN.test(text)) return [{ text, keep: false }]
  const parts: PhrasePart[] = []
  // 先切出词表里的词（整词保留），其余部分再交给分词器。
  for (const chunk of text.split(KEEP_RE)) {
    if (!chunk) continue
    if (KEEP_WORDS.includes(chunk)) {
      parts.push({ text: chunk, keep: true })
      continue
    }
    pushSegments(parts, seg, chunk)
  }
  return parts
}

function pushSegments(parts: PhrasePart[], seg: WordSegmenter, text: string): void {
  for (const s of seg.segment(text)) {
    const keep = Boolean(s.isWordLike) && HAN.test(s.segment) && s.segment.length > 1
    const last = parts[parts.length - 1]
    if (last && last.keep === keep && !keep) last.text += s.segment
    else parts.push({ text: s.segment, keep })
  }
}
