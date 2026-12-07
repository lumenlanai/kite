// 在我的电脑上做一件事时，运行到哪一步的叫法与「比平时久」的秒数。阶段枚举只有b 一份，这里照抄、不增减。
export type ImagePhase = 'connecting' | 'preparing' | 'thinking' | 'painting' | 'collecting' | 'uploading'
export type SitePhase = 'connecting' | 'preparing' | 'thinking' | 'writing' | 'publishing'
export const IMAGE_PHASES: ImagePhase[] = ['connecting', 'preparing', 'thinking', 'painting', 'collecting', 'uploading']
export const SITE_PHASES: SitePhase[] = ['connecting', 'preparing', 'thinking', 'writing', 'publishing']
/** 每一步超过多少秒算「比平时久」（只提示，不自动做任何事）。 */
export const PHASE_SLOW: Record<string, number> = { connecting: 30, preparing: 60, thinking: 180, painting: 240, collecting: 60, uploading: 120, writing: 900, publishing: 120 }
