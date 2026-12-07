// 记忆图书馆的区域配色：星图的行星、导览图例、列表目录的圆点共用这一份，
// 同一个顶层区域在哪里都是同一个颜色。只作识别，不作按钮色。
// 一组明度、饱和度相近的低饱和色，从品牌蓝出发取色相：放在深蓝页面上不跳，彼此也不抢。
// 浅色主题用同色相、深一档的版本，保证在纸面上的对比。
export const REGION_TONES_LIGHT = ['#3F74A8', '#3C8578', '#94784A', '#A0605F', '#6C67A8', '#3D8293', '#8B5E87', '#6A7F48'] as const
export const REGION_TONES_DARK = ['#7EA6D2', '#74AFA3', '#C2AA80', '#C49393', '#A09CD2', '#7DB2C1', '#B894B4', '#A2B281'] as const

/** 顶层区域的色序：按路径排序后的位置；与星图 buildMemoryGraph 的顺序一致。 */
export function regionToneIndex(folder: string, topFolders: string[]): number {
  const top = folder.split('/')[0]!
  const sorted = [...topFolders].sort((a, b) => a.localeCompare(b))
  return Math.max(0, sorted.indexOf(top)) % REGION_TONES_LIGHT.length
}
