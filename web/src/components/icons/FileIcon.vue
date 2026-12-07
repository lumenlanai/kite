<script setup lang="ts">
// 文件图标：定制内联 SVG，共享同一折角文档
// 外形（图标族视觉统一），仅内部小图形随 name 后缀猜的富预览分类切换：image=山峦缩略图、
// pdf=文本行、html=尖括号、其余（含未知/代码/文本）= 空白折角文档。size + currentColor 随主题。
import { computed } from 'vue'
import { filePreviewKindOf } from '../../util/filePreviewKind'

const props = withDefaults(defineProps<{ size?: number | string; name?: string }>(), {
  size: 16,
  name: '',
})
const kind = computed(() => (props.name ? filePreviewKindOf(props.name) : ''))
</script>

<template>
  <svg
    class="ki"
    :width="size"
    :height="size"
    viewBox="0 0 24 24"
    fill="none"
    stroke="currentColor"
    stroke-width="1.7"
    stroke-linecap="round"
    stroke-linejoin="round"
    aria-hidden="true"
  >
    <path d="M14 3H7a2 2 0 0 0-2 2v14a2 2 0 0 0 2 2h10a2 2 0 0 0 2-2V8Z" />
    <path d="M14 3v5h5" />
    <g v-if="kind === 'image'">
      <circle cx="9.3" cy="12.3" r="1.1" />
      <path d="M6.3 18l3.2-3.2a1 1 0 0 1 1.4 0l1.6 1.6M12.5 16.4l1.2-1.2a1 1 0 0 1 1.4 0L17.7 18" />
    </g>
    <path v-else-if="kind === 'pdf'" d="M8 13h8M8 16h8M8 19h5" />
    <path v-else-if="kind === 'html'" d="M9.3 12.5 7.3 15l2 2.5M14.7 12.5l2 2.5-2 2.5" />
  </svg>
</template>

<style scoped>
.ki {
  display: inline-block;
  vertical-align: middle;
  flex: none;
}
</style>
