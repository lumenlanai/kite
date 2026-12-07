<script setup lang="ts">
// 默认工作目录选择：不手输，只在「已知目录」里选，或用目录浏览器去选（在线时才能浏览）。
// 分组单选：沿用机器自带 / 最近用过 / 可访问的目录 / 其他（当前设的值、刚浏览选中的）。浏览器锁在可访问目录内，选出的目录一定合规。
// 只改待存值（v-model）：设备页的「默认工作目录」弹框与机器设置弹框「基本设置」共用，都是点保存才提交。
import { computed, ref } from 'vue'
import DirPicker from './DirPicker.vue'
import { recentWorkspaces } from '../stores/dir'
import { workspaceWithinPrefixes } from '../util/workspacePaths'
import { reportedFolder } from '../util/machineDefaults'
import { t } from '../i18n'
import type { Machine } from '../wire/view'

const props = defineProps<{ machine: Machine; modelValue: string; busy?: boolean }>()
const emit = defineEmits<{ 'update:modelValue': [dir: string] }>()

const browsing = ref(false)
const browsed = ref('') // 本次从目录浏览器选中的，列进「其他」组
const accessible = computed(() => props.machine.workspaces ?? [])
const reported = computed(() => reportedFolder(props.machine))
const saved = computed(() => props.machine.defaultWorkspace ?? '')

interface Group { key: string; title: string; dirs: string[] }
const groups = computed<Group[]>(() => {
  const seen = new Set<string>([''])
  const take = (list: string[]) => list.filter((d) => d && !seen.has(d) && (seen.add(d), true))
  const recent = take(
    recentWorkspaces(props.machine.id).filter((d) => !accessible.value.length || workspaceWithinPrefixes(d, accessible.value)),
  )
  const acc = take(accessible.value)
  const other = take([saved.value, browsed.value, props.modelValue])
  return [
    { key: 'recent', title: t('dev.folder.recent'), dirs: recent },
    { key: 'accessible', title: t('dev.folder.accessible'), dirs: acc },
    { key: 'other', title: t('dev.folder.other'), dirs: other },
  ].filter((g) => g.dirs.length)
})
const name = `dfp-${Math.random().toString(36).slice(2, 8)}`
const pick = (dir: string) => { if (!props.busy) emit('update:modelValue', dir) }
function onBrowse(dir: string) {
  browsing.value = false
  browsed.value = dir
  pick(dir)
}
</script>

<template>
  <div class="dfp" role="radiogroup" :aria-label="t('dev.kv.workspace')" data-testid="folder-picker">
    <label class="dfp-opt" :class="{ on: modelValue === '' }" data-dir="" data-testid="folder-choice">
      <input type="radio" class="dfp-radio" :name="name" value="" :checked="modelValue === ''" :disabled="busy" @change="pick('')" />
      <span class="dfp-txt">
        <span class="dfp-main">{{ t('dev.folder.follow') }}</span>
        <span v-if="reported" class="dfp-path sub">{{ reported }}</span>
      </span>
      <span v-if="saved === ''" class="dfp-tag">{{ t('dev.edit.current') }}</span>
    </label>
    <template v-for="g in groups" :key="g.key">
      <p class="dfp-grp">{{ g.title }}</p>
      <label v-for="d in g.dirs" :key="d" class="dfp-opt" :class="{ on: modelValue === d }" :data-dir="d" data-testid="folder-choice">
        <input type="radio" class="dfp-radio" :name="name" :value="d" :checked="modelValue === d" :disabled="busy" @change="pick(d)" />
        <span class="dfp-txt"><span class="dfp-path">{{ d }}</span></span>
        <span v-if="saved === d" class="dfp-tag">{{ t('dev.edit.current') }}</span>
      </label>
    </template>
    <button type="button" class="dfp-browse" :disabled="busy || !machine.online" data-testid="folder-browse" @click="browsing = true">
      <i class="wb-ico" style="--src: url(/icons/wb/folder.svg)" aria-hidden="true"></i>{{ t('dev.folder.browse') }}
    </button>
    <p v-if="!machine.online" class="dfp-note" data-testid="folder-offline">{{ t('dev.folder.browseOffline') }}</p>
    <DirPicker v-if="browsing" :machine-id="machine.id" :prefixes="accessible" modal @select="onBrowse" @close="browsing = false" />
  </div>
</template>

<style scoped>
.dfp { display: grid; gap: 2px; }
.dfp-grp { margin: 12px 0 4px; padding: 0 10px; font-size: 12px; font-weight: 600; color: var(--ink-faint); }
.dfp-opt { position: relative; display: grid; grid-template-columns: 16px minmax(0, 1fr) auto; align-items: start; gap: 10px; padding: 9px 10px; border-radius: 10px; cursor: pointer; transition: background .15s; }
.dfp-opt:hover { background: var(--paper-3, rgba(127,127,127,.08)); }
.dfp-opt.on { background: color-mix(in srgb, var(--azure) 9%, transparent); }
.dfp-opt:has(.dfp-radio:disabled) { cursor: default; }
/* 静止时左边缘以单选圈为准（行背景只在悬停 / 选中时出现），分组标题、浏览按钮、说明都对齐到这条线。 */
/* 原生单选保留键盘方向键与读屏语义，只换外观。 */
.dfp-radio { appearance: none; width: 16px; height: 16px; margin: 2px 0 0; border: 1.5px solid var(--ink-faint); border-radius: 50%; background: var(--paper); cursor: inherit; transition: border-color .15s, box-shadow .15s; }
.dfp-radio:checked { border-color: var(--azure); box-shadow: inset 0 0 0 3.5px var(--paper), inset 0 0 0 8px var(--azure); }
.dfp-radio:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
.dfp-txt { display: grid; gap: 3px; min-width: 0; }
.dfp-main { font-size: 13.5px; line-height: 20px; color: var(--ink); }
.dfp-path { font-family: var(--mono); font-size: 13px; line-height: 20px; color: var(--ink); overflow-wrap: anywhere; }
.dfp-path.sub { font-size: 12px; line-height: 18px; color: var(--ink-2); }
.dfp-tag { align-self: center; padding: 1px 7px; font-size: 11.5px; line-height: 18px; color: var(--ink-2); background: var(--paper-3, rgba(127,127,127,.12)); border-radius: 999px; white-space: nowrap; }
.dfp-browse { display: inline-flex; align-items: center; gap: 8px; justify-self: start; margin: 10px 10px 0; padding: 7px 12px; font: inherit; font-size: 13px; color: var(--azure-ink, var(--azure)); background: none; border: 1px dashed color-mix(in srgb, currentColor 55%, transparent); border-radius: 8px; cursor: pointer; }
.dfp-browse .wb-ico { width: 15px; height: 15px; }
.dfp-browse:hover:not(:disabled) { background: color-mix(in srgb, var(--azure) 7%, transparent); }
.dfp-browse:disabled { color: var(--ink-faint); cursor: not-allowed; }
.dfp-note { margin: 8px 0 0; padding: 0 10px; font-size: 12px; line-height: 1.6; color: var(--ink-2); text-wrap: pretty; }
</style>
