<script setup lang="ts">
// 详情的头部（三种形态共用）：图标、名称、标记（已下载 / 已停用 / 正在安装 / 自建）、「更多」菜单；
// 下面一句描述；有事要你做时一条提示条（这一项自己的状态内容，固定在描述下面，带那件事的按钮；没有事就没有这一条）。
// 标题允许换行、不截断；标记定宽不被挤压。面包屑在设置 · 插件的固定区（settings/SettingsPlugins.vue），不在这里。
import { computed, ref } from 'vue'
import { useRouter } from 'vue-router'
import { useSettingsUiStore } from '../../stores/settingsUi'
import type { PluginView } from '../../api/plugins'
import PhraseText from '../PhraseText.vue'
import PopupMenu from '../PopupMenu.vue'
import type { PluginAct } from './PluginDetail.vue'
import PluginTile from './PluginTile.vue'
import { pluginMenu, pluginTodo } from './pluginMenu'
import { pluginStatus, pname, pt, waitingForMachine } from './pluginText'

const props = defineProps<{ plugin: PluginView; desc?: string; info?: string; /** 正在找它用的那一把密钥。 */ keyBusy?: boolean }>()
const emit = defineEmits<{ act: [act: PluginAct] }>()
const p = computed(() => props.plugin)
const router = useRouter()
const ui = useSettingsUiStore()
// 应用：「打开」把人带到应用页（停用时不显示）。
function openApp() { if (p.value.app) { ui.close(); void router.push(p.value.app.opens) } }

const mark = computed(() => {
  const x = p.value
  if (x.state === 'installing' && pluginStatus(x).cls === 'warn') return { text: pt('plugins.state.needsYou'), check: false, tone: 'warn' }
  if (waitingForMachine(x)) return { text: pt('plugins.state.waitingMachine'), check: false, tone: 'off' }
  if (x.state === 'installing') return { text: pt('plugins.state.installing'), check: false, tone: 'az' }
  if (x.state === 'disabled') return { text: pt('plugins.state.disabled'), check: false, tone: 'off' }
  if (x.state === 'failed') return { text: pt('plugins.state.failed'), check: false, tone: 'bad' }
  if (x.state === 'broken') return { text: pt('plugins.state.broken'), check: false, tone: 'bad' }
  if (x.state === 'revoked') return { text: pt('plugins.state.revoked'), check: false, tone: 'bad' }
  if (x.kind !== 'package') return { text: pt('plugins.mark.own'), check: false, tone: '' }
  return { text: pt('plugins.mark.installed'), check: true, tone: '' }
})
const todo = computed(() => pluginTodo(p.value))
/** 提示条：要你处理的那件事；停用时写一句停用的后果。没有事就不出现。 */
const bar = computed<{ text: string; tone: string } | null>(() => {
  const x = p.value
  if (x.state === 'disabled') return { text: pt('plugins.need.disabled'), tone: '' }
  const s = pluginStatus(x)
  return s.need ? { text: s.need, tone: s.cls } : null
})

const moreOpen = ref(false)
const moreBtn = ref<HTMLElement | null>(null)
const moreItems = computed(() => pluginMenu(p.value, (a) => { moreOpen.value = false; emit('act', a) }))
</script>

<template>
  <header class="pdh" :class="{ app: p.app }">
    <PluginTile :name="pname(p)" :kind="p.kind" :size="44" :icon-sha256="p.iconSha256" />
    <h2 data-testid="plugin-pane-title">{{ pname(p) }}</h2>
    <span class="pdh-r">
      <button v-if="p.app && p.state !== 'disabled'" type="button" class="wb-btn pdh-open" data-testid="plugin-open-app" @click="openApp">{{ pt('apps.open') }}</button>
      <span v-if="p.app" class="pdh-mark" data-tone="az" data-testid="plugin-app-badge">{{ pt('apps.badge') }}</span>
      <span class="pdh-mark" :data-tone="mark.tone" data-testid="plugin-state"><span v-if="mark.check" class="wb-ico" style="--src: url(/icons/wb/check.svg)" aria-hidden="true"></span>{{ mark.text }}</span>
      <button
        v-if="moreItems.length" ref="moreBtn" type="button" class="pdh-kebab" aria-haspopup="menu" :aria-expanded="moreOpen" :aria-label="pt('plugins.act.more')" data-testid="plugin-more"
        @click="moreOpen = !moreOpen"
      ><span class="wb-ico" style="--src: url(/icons/wb/more.svg)" aria-hidden="true"></span></button>
      <PopupMenu v-if="moreItems.length" :open="moreOpen" :anchor="moreBtn" :items="moreItems" :label="pt('plugins.act.more')" testid="plugin-more-menu" @close="moreOpen = false" />
    </span>
  </header>
  <p v-if="desc" class="pdh-desc">{{ desc }}</p>
  <p v-if="info" class="pdh-info"><span class="wb-ico" style="--src: url(/icons/wb/shield.svg)" aria-hidden="true"></span>{{ info }}</p>
  <div v-if="bar" class="pdh-bar" :data-tone="bar.tone" data-testid="plugin-note">
    <span class="wb-ico" style="--src: url(/icons/wb/waiting.svg)" aria-hidden="true"></span>
    <span class="pdh-bar-t"><PhraseText :text="bar.text" /></span>
    <button v-if="todo" type="button" class="wb-btn wb-wait" :class="{ danger: todo.act === 'uninstall' }" :aria-busy="(keyBusy && todo.act === 'replaceKey') || undefined" data-testid="plugin-primary" @click="emit('act', todo.act)">{{ todo.label }}</button>
  </div>
</template>

<style scoped>
.pdh { display: flex; align-items: center; gap: 14px; min-height: 48px; }
.pdh h2 { flex: 1 1 auto; min-width: 0; margin: 0; color: var(--ink); font-size: 20px; font-weight: 600; line-height: 1.35; overflow-wrap: anywhere; line-break: strict; }
.pdh-r { flex: none; display: flex; align-items: center; gap: 6px; }
.pdh-mark { display: inline-flex; align-items: center; justify-content: center; gap: 4px; min-width: 4.5em; padding: 2px 10px; border: 1px solid var(--line); border-radius: 999px; color: var(--ink-2); font-size: 12px; white-space: nowrap; box-sizing: border-box; }
.pdh-mark .wb-ico { width: 12px; height: 12px; }
.pdh-mark[data-tone='az'] { border-color: var(--azure-soft); color: var(--azure-ink); }
.pdh-mark[data-tone='warn'] { border-color: var(--gold-line); color: var(--gold-ink); }
.pdh-mark[data-tone='off'] { color: var(--ink-faint); }
.pdh-mark[data-tone='bad'] { border-color: color-mix(in srgb, var(--vermilion) 40%, transparent); color: var(--verm-ink); }
.pdh-kebab { display: inline-flex; align-items: center; justify-content: center; width: 30px; height: 30px; border: 0; border-radius: 8px; background: none; color: var(--ink-2); cursor: pointer; }
.pdh-kebab:hover, .pdh-kebab[aria-expanded='true'] { background: var(--paper-3); color: var(--ink); }
.pdh-desc { margin: 10px 0 0; color: var(--ink-2); font-size: 13.5px; line-height: 1.65; line-break: strict; text-wrap: pretty; }
.pdh-info { display: flex; align-items: center; gap: 6px; margin: 8px 0 0; color: var(--ink-faint); font-size: 12px; line-height: 1.6; }
.pdh-info .wb-ico { width: 12px; height: 12px; }
/* 提示条：这一项自己的状态，位置固定在描述下面；没有事就没有它（不是插进来的提示） */
.pdh-bar { display: flex; align-items: center; gap: 10px; margin-top: 16px; padding: 9px 10px 9px 14px; border: 1px solid var(--line); border-radius: 10px; background: var(--paper-3); color: var(--ink-2); font-size: 13px; line-height: 1.55; }
.pdh-bar .wb-ico { flex: none; }
.pdh-bar-t { flex: 1 1 auto; min-width: 0; line-break: strict; text-wrap: pretty; }
.pdh-bar .wb-btn { flex: none; }
.pdh-bar .wb-btn.danger { border-color: var(--vermilion); color: var(--verm-ink); }
.pdh-bar[data-tone='warn'] { border-color: var(--gold-line); background: var(--gold-wash); color: var(--gold-ink); }
.pdh-bar[data-tone='bad'] { border-color: color-mix(in srgb, var(--vermilion) 40%, transparent); background: var(--verm-wash); color: var(--verm-ink); }
.pdh-bar[data-tone='az'] { border-color: var(--azure-soft); background: var(--azure-wash); color: var(--azure-ink); }
/* 应用多一个「打开」和一枚标记，手机上放到名字下面，名字不被挤成一字一行。 */
@media (max-width: 560px) { .pdh.app { flex-wrap: wrap; gap: 8px 14px; } .pdh.app h2 { flex-basis: calc(100% - 58px); } .pdh.app .pdh-r { padding-left: 58px; } }
@media (max-width: 560px) { .pdh-bar { flex-wrap: wrap; } .pdh-bar-t { flex-basis: calc(100% - 28px); } }
</style>
