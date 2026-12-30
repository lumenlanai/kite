// 设置弹窗底部动作栏的挂载点。
//
// 各 tab 的主操作（目前只有「自动问候」的保存）挂到这里，与「关闭」同一行：此前保存按钮跟着内容
// 一起滚在窗体中部、关闭固定在窗体底部，两个按钮一上一下（用户 2026-07-24 反馈）。
// 弹窗仍不做跨 tab 的事务提交——底部呈现的始终是**当前 tab 自己的**操作。
//
// 注入缺省为 null：tab 组件被单独挂载（单测 / 复用）时没有底部动作栏，动作条就地渲染。
import type { InjectionKey, Ref } from 'vue'

export const settingsFootSlot: InjectionKey<Ref<HTMLElement | null>> = Symbol('settingsFootSlot')

/** 由 SettingsPlugins 注入自己所属的 mode：apps 与 plugins 两栏用 v-show 常驻，底栏动作必须只属于当前页签。 */
export type PluginFootMode = 'app' | 'plugin'
export const pluginFootMode: InjectionKey<PluginFootMode> = Symbol('pluginFootMode')
