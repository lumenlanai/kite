// 预览用的项目预案（假数据）：真实产品里预案正文存在对象存储里，元数据由服务端列出。
import { reactive } from 'vue'

export interface PlanDoc {
  id: string
  project: string
  title: string
  /** 从哪个群聊的哪次纪要存来的。 */
  from: string
  savedAt: string
  version: number
  body: string
}

const ago = (min: number) => new Date(Date.now() - min * 60_000).toISOString()
function bodyOf(m: { conclusion: string[]; disagreement: string[]; open: string[] }): string {
  return ['## 结论', ...m.conclusion.map((x) => `- ${x}`), '', '## 分歧', ...m.disagreement.map((x) => `- ${x}`), '', '## 待定', ...m.open.map((x) => `- ${x}`)].join('\n')
}

// i18n-allow-block-start
export const planDocs = reactive<PlanDoc[]>([
  { id: 'pl_1', project: '人生牌局', title: '预案：先做两周小额验证', from: '人生牌局 PRD 评估', savedAt: ago(60 * 20), version: 2,
    body: bodyOf({ conclusion: ['两周小额验证，预算 ¥3000', '判定线：七日留存 25%'], disagreement: ['单人内容能撑多久：codex 认为够两周，Fable 认为第 10 天开始重复'], open: ['投放渠道选哪个'] }) },
  { id: 'pl_2', project: '云鸢核心库 kite', title: '预案：插件边界放在工具注册层', from: '插件化拆分', savedAt: ago(60 * 30), version: 1,
    body: bodyOf({ conclusion: ['插件只登记工具与页面，不碰投递'], disagreement: ['数据表是否允许插件自带迁移'], open: ['换钉时的迁移号段怎么分'] }) },
])
// i18n-allow-block-end

export function savePlanPreview(p: { project: string; title: string; from: string; minutes: { conclusion: string[]; disagreement: string[]; open: string[] } }): string {
  const id = `pl_${Date.now()}`
  planDocs.unshift({ id, project: p.project.trim(), title: p.title.trim(), from: p.from, savedAt: new Date().toISOString(), version: 1, body: bodyOf(p.minutes) })
  return id
}
