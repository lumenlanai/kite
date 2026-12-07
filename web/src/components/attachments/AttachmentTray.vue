<script setup lang="ts">
// 输入框上方的附件卡片排：一张卡一个文件，横向放不下就横向滚动。全站只有这一份。
// 预览全在浏览器本地做（图片 / 视频走对象地址，文本读头几行），不先上传再预览。
// 文件从哪来、怎么传由 composables/useAttachments 管，这里只管画。
import { onBeforeUnmount, ref, watch } from 'vue'
import type { AttachmentItem, AttachmentRemotePreview } from '../../composables/useAttachments'
import { previewKind } from '../../util/attachmentKind'
import AttachmentCard from './AttachmentCard.vue'

const props = defineProps<{ items: AttachmentItem[]; remote?: AttachmentRemotePreview }>()
const emit = defineEmits<{ remove: [id: string]; retry: [id: string] }>()

const TEXT_PREVIEW_BYTES = 4096
const HEAD_LINES = 8
// 对象地址与文本头按条目编号缓存：列表增删时只处理新增的，不为已有的卡重算。
const urls = ref<Record<string, string>>({})
const heads = ref<Record<string, string>>({})

watch(
  () => props.items.map((x) => x.id).join('|'),
  () => {
    const alive = new Set(props.items.map((x) => x.id))
    for (const id of Object.keys(urls.value)) {
      if (alive.has(id)) continue
      URL.revokeObjectURL(urls.value[id]!)
      delete urls.value[id]
    }
    for (const id of Object.keys(heads.value)) if (!alive.has(id)) delete heads.value[id]
    for (const x of props.items) {
      const kind = previewKind(x.name, x.mime)
      // 没有本机文件的已上传条目：缩略图向会话所在电脑取（取回之前画类型图标，取不到就一直是文件名与大小，不报错）。
      if (!x.file) {
        if (x.remotePath && kind === 'image') props.remote?.want([x.remotePath])
        continue
      }
      if ((kind === 'image' || kind === 'video') && !urls.value[x.id]) urls.value[x.id] = URL.createObjectURL(x.file)
      if (kind === 'text' && heads.value[x.id] === undefined) {
        heads.value[x.id] = ''
        void x.file
          .slice(0, TEXT_PREVIEW_BYTES)
          .text()
          .then((text) => {
            if (!text.includes('\0')) heads.value[x.id] = text.split('\n').slice(0, HEAD_LINES).join('\n')
          })
          .catch(() => {
            /* 读不出来就只显示类型图标 */
          })
      }
    }
  },
  { immediate: true },
)
onBeforeUnmount(() => {
  for (const u of Object.values(urls.value)) URL.revokeObjectURL(u)
})
</script>

<template>
  <ul v-if="items.length" class="atr" data-testid="attachment-tray">
    <li v-for="x in items" :key="x.id" class="atr-li">
      <AttachmentCard
        :name="x.name"
        :url="urls[x.id] ?? (x.remotePath ? remote?.urlOf(x.remotePath) : undefined)"
        :mime="x.mime"
        :size="x.size"
        :head="heads[x.id]"
        :state="x.state"
        removable
        @remove="emit('remove', x.id)"
        @retry="emit('retry', x.id)"
      />
    </li>
  </ul>
</template>

<style scoped>
.atr { list-style: none; margin: 0; padding: 0 0 2px; display: flex; gap: 8px; overflow-x: auto; min-width: 0; scrollbar-width: thin; }
.atr-li { flex: none; }
</style>
