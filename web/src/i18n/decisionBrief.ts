// 提问卡的「要定的点」：每一点一句话、一句推荐，依据按点展开；自由文字只作补充说明。
export const decisionBriefZh = {
  'decision.brief.label': '要你定的事',
  'decision.brief.recommend': '推荐：{text}',
  'decision.brief.recommendTag': '推荐',
  'decision.brief.basisShow': '依据',
  'decision.brief.basisHide': '收起依据',
  'decision.brief.noteShow': '补充说明',
  'decision.brief.noteHide': '收起补充说明',
  'decision.brief.acceptOne': '按推荐',
  'decision.brief.acceptAll': '都按推荐',
  'decision.brief.answerHint': '要改哪一条，直接写「第 2 条改成…」',
}

export const decisionBriefEn: Record<keyof typeof decisionBriefZh, string> = {
  'decision.brief.label': 'What you need to decide',
  'decision.brief.recommend': 'Suggested: {text}',
  'decision.brief.recommendTag': 'Suggested',
  'decision.brief.basisShow': 'Why',
  'decision.brief.basisHide': 'Hide why',
  'decision.brief.noteShow': 'More details',
  'decision.brief.noteHide': 'Hide details',
  'decision.brief.acceptOne': 'Go with the suggestion',
  'decision.brief.acceptAll': 'Go with all suggestions',
  'decision.brief.answerHint': 'To change one, write e.g. "Change 2 to …"',
}
