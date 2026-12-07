// 授权卡原文里标出的看不见 / 不常见字符，在中文界面上的叫法（[汇流 DC-5c] round-91）。
// 英文界面照旧用 Unicode 名称（unicodeHidden.generated.ts）；中文界面按下表说人话，表外的一律叫「不可见字符」，
// 不把英文名称漏到中文界面上。码位标记（U+202E）在卡上另行显示，这里只管名字。
// 按区间查：[起, 止, 叫法]，先匹配到的为准。
const ZH_RANGES: ReadonlyArray<readonly [number, number, string]> = [
  [0x0000, 0x0000, '空字符'],
  [0x0009, 0x0009, '制表符'],
  [0x000b, 0x000b, '垂直制表符'],
  [0x000c, 0x000c, '换页符'],
  [0x000d, 0x000d, '回车符'],
  [0x001b, 0x001b, '转义控制符'],
  [0x0001, 0x001f, '控制字符'],
  [0x007f, 0x007f, '删除控制符'],
  [0x0080, 0x009f, '控制字符'],
  [0x00a0, 0x00a0, '不换行空格'],
  [0x00ad, 0x00ad, '软连字符'],
  [0x034f, 0x034f, '不可见的连接符'],
  [0x061c, 0x061c, '阿拉伯文方向标记'],
  [0x115f, 0x1160, '韩文填充符'],
  [0x3164, 0x3164, '韩文填充符'],
  [0xffa0, 0xffa0, '韩文填充符'],
  [0x1680, 0x1680, '特殊空格'],
  [0x180b, 0x180d, '变体选择符'],
  [0x180f, 0x180f, '变体选择符'],
  [0x180e, 0x180e, '蒙古文元音分隔符'],
  [0x2000, 0x200a, '特殊宽度的空格'],
  [0x200b, 0x200b, '零宽空格'],
  [0x200c, 0x200c, '零宽不连字符'],
  [0x200d, 0x200d, '零宽连字符'],
  [0x200e, 0x200e, '从左到右标记'],
  [0x200f, 0x200f, '从右到左标记'],
  [0x2028, 0x2028, '行分隔符'],
  [0x2029, 0x2029, '段落分隔符'],
  [0x202a, 0x202a, '从左到右嵌入'],
  [0x202b, 0x202b, '从右到左嵌入'],
  [0x202c, 0x202c, '结束方向改写'],
  [0x202d, 0x202d, '从左到右改写方向'],
  [0x202e, 0x202e, '从右到左改写方向'],
  [0x202f, 0x202f, '窄不换行空格'],
  [0x205f, 0x205f, '特殊宽度的空格'],
  [0x2060, 0x2060, '零宽不换行符'],
  [0x2066, 0x2066, '从左到右隔离'],
  [0x2067, 0x2067, '从右到左隔离'],
  [0x2068, 0x2068, '方向隔离'],
  [0x2069, 0x2069, '结束方向隔离'],
  [0x3000, 0x3000, '全角空格'],
  [0xfe00, 0xfe0f, '变体选择符'],
  [0xfeff, 0xfeff, '零宽不换行空格'],
  [0xe0001, 0xe007f, '标签字符'],
  [0xe0100, 0xe01ef, '变体选择符'],
]

/** 表外的看不见字符（以及未分配的码位）在中文界面上的统一叫法。 */
const HIDDEN_CHAR_FALLBACK_ZH = '不可见字符'

export function hiddenCharNameZh(cp: number): string {
  for (const [lo, hi, label] of ZH_RANGES) if (cp >= lo && cp <= hi) return label
  return HIDDEN_CHAR_FALLBACK_ZH
}

// 混用字母提示里各字符所属的文字（与 SCRIPT_RANGES 的键一一对应）。
const SCRIPT_ZH: Readonly<Record<string, string>> = {
  Latin: '拉丁字母',
  Greek: '希腊字母',
  Cyrillic: '西里尔字母',
  Armenian: '亚美尼亚字母',
  Georgian: '格鲁吉亚字母',
  Cherokee: '切罗基字母',
  Coptic: '科普特字母',
}

export function scriptNameZh(script: string): string {
  return SCRIPT_ZH[script] ?? '其他文字'
}
