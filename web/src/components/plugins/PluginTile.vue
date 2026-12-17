<script setup lang="ts">
// 插件的图标块：插件包有图标（iconSha256，规范 §4.3.1 的固定文件）时显示图标，没有、取不到或显示失败才显示名字的第一个字（字标）；
// 自建服务、自建说明用各自的图形。图形是 public/icons/wb/ 下的独立 SVG，按 mask 着色，深浅两套主题同一份。
// 图标经 fetchPluginIconURL 带登录头取字节、转成 blob: 地址，只放进 <img>（不用 object / embed / iframe，也不把 SVG 插进页面）。
// 取图期间只显示底板、不显示字；三种情况方块尺寸一样，所在行的位置与高度都不变。
import { computed, ref, watch } from 'vue'
import { fetchPluginIconURL, type PluginKind } from '../../api/plugins'

const props = withDefaults(defineProps<{ name: string; kind?: PluginKind; size?: number; iconSha256?: string }>(), { kind: 'package', size: 36, iconSha256: '' })
const glyph = computed(() => (props.kind === 'custom_tools' ? '/icons/wb/plug-own.svg' : props.kind === 'custom_guide' ? '/icons/wb/doc.svg' : ''))
const letter = computed(() => Array.from(props.name.trim())[0]?.toUpperCase() ?? '')

const phase = ref<'letter' | 'loading' | 'img'>('letter')
const src = ref('')
watch(
  () => (props.kind === 'package' ? props.iconSha256 : ''),
  async (sha) => {
    src.value = ''
    if (!sha) { phase.value = 'letter'; return }
    phase.value = 'loading'
    try {
      const url = await fetchPluginIconURL(sha)
      if (sha !== props.iconSha256) return
      src.value = url
      phase.value = 'img'
    } catch {
      if (sha === props.iconSha256) phase.value = 'letter'
    }
  },
  { immediate: true },
)
</script>

<template>
  <span class="ptl" :class="{ 'ptl--img': phase !== 'letter' && !glyph }" :style="{ '--s': `${size}px` }" aria-hidden="true" :data-icon="phase !== 'letter' && !glyph ? phase : undefined">
    <span v-if="glyph" class="wb-ico ptl-g" :style="{ '--src': `url(${glyph})` }"></span>
    <img v-else-if="phase === 'img'" class="ptl-i" :src="src" alt="" draggable="false" @error="phase = 'letter'" />
    <span v-else-if="phase === 'letter'" class="ptl-l">{{ letter }}</span>
  </span>
</template>

<style scoped>
.ptl { flex: none; display: inline-flex; align-items: center; justify-content: center; width: var(--s); height: var(--s); border: 1px solid var(--line); border-radius: calc(var(--s) * .28); background: var(--paper); color: var(--ink-2); box-sizing: border-box; overflow: hidden; }
.ptl-l { font-size: calc(var(--s) * .44); font-weight: 600; line-height: 1; }
.ptl-g { width: calc(var(--s) * .46); height: calc(var(--s) * .46); }
/* 带图标的方块：底色用 --icon-plate（浅色白、深色浅灰），图像四边各留边长的 10%，contain 居中、不拉伸、不裁切 */
.ptl--img { padding: calc(var(--s) * .1); background: var(--icon-plate); }
.ptl-i { display: block; width: 100%; height: 100%; object-fit: contain; }
</style>
