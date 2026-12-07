// 行动页页头（标题与页签那一行）留一个位置给对话页头的「最近进展」：页头提供这个位置，
// 里面的 CompanionHead 把进展传送进来，元信息那一行就不再被它挤满。位置不存在（没有页头包着）时进展仍留在元信息行。
import type { InjectionKey, Ref } from 'vue'

export const pageHeadNoticeKey: InjectionKey<Ref<HTMLElement | null>> = Symbol('pageHeadNotice')
