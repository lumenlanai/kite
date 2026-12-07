<script setup lang="ts">
// 对话文件卡复用 FilePreviewModal，从会话所在的电脑读取文件。
// 表头多一个「下载」，下载与文件页同一条路、同一道内嵌浏览器守门。
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import FilePreviewModal from '../FilePreviewModal.vue'
import { locale } from '../../i18n'
import { filePreviewKindOf } from '../../util/filePreviewKind'
import { chatMessages } from '../../i18n/chat'
import { downloadWord, useFileDownload } from './chatDownload'
import type { FileLocation } from './chatTypes'

// 视频卡点开时带来的播放地址（本页暂存或新鲜的缓存地址）、自动播放、元数据回报；其它文件没有这些。
const props = defineProps<{ file: FileLocation & { mediaUrl?: string; autoplay?: boolean; onMediaReady?: (url: string, obtainedAt: number, durationMs?: number) => void } }>()
const emit = defineEmits<{ close: [] }>()
const words = computed(() => chatMessages[locale.value])
const dl = useFileDownload()
const phase = computed(() => dl.phaseOf(props.file))
const download = () => dl.download(props.file)
const label = computed(() => words.value[downloadWord(phase.value)])
// 对话里点开的视频排窄屏浮层（见下方 .cfp-video）；其它文件、其它宿主的预览不受影响。
const isVideo = computed(() => filePreviewKindOf(props.file.name) === 'video')

// 焦点：打开时进到浮层里，关闭后回到点开它的那个按钮（卡片画面）。
const modal = ref<{ $el: HTMLElement } | null>(null)
let opener: HTMLElement | null = null
onMounted(() => {
  opener = document.activeElement instanceof HTMLElement ? document.activeElement : null
  const card = modal.value?.$el.querySelector<HTMLElement>('[role="dialog"]')
  card?.setAttribute('tabindex', '-1')
  card?.focus({ preventScroll: true })
})
onBeforeUnmount(() => opener?.focus({ preventScroll: true }))
</script>

<template>
  <Teleport to="body">
    <FilePreviewModal
      ref="modal"
      :class="{ 'cfp-video': isVideo }"
      :name="file.name"
      :machine-id="file.machineId"
      :root="file.root"
      :rel-path="file.relPath"
      :download="download"
      :media-url="file.mediaUrl"
      :autoplay="file.autoplay"
      :on-media-ready="file.onMediaReady"
      @close="emit('close')"
    >
      <template #actions>
        <button type="button" class="fp-btn cfp-dl" :class="{ warn: phase === 'failed' }" :disabled="phase === 'busy'" data-testid="chat-file-download" @click="download">{{ label }}</button>
      </template>
    </FilePreviewModal>
  </Teleport>
</template>

<style scoped>
.cfp-dl {
  border: 1px solid var(--azure-soft);
  background: none;
  color: var(--azure-ink);
  font-size: 11.5px;
  padding: 3px 9px;
  border-radius: 5px;
  cursor: pointer;
}
.cfp-dl.warn {
  border-color: var(--vermilion);
  color: var(--verm-ink);
}
.cfp-dl:disabled {
  opacity: 0.7;
  cursor: default;
}
</style>

<style>
/* 对话视频浮层样式仅应用于对话页，不影响文件页的预览。
   选择器带上面板一层：要压过 FilePreview 自己的 scoped 规则（如 .fp-body.media-mode 的内边距）。
   放不了 / 载入不了时，那句话与「重试」作为一组居中在内容区中间。 */
.fp-modal-mask.cfp-video .fp-modal-card .fp-body.media-mode > .fp-media-failed {
  flex: 1;
  align-self: stretch;
  justify-content: center;
}
/* 窄屏：面板占满宽、高度随内容；表头文件名与下载 / 全屏 / 关闭同一行；内容区固定 16:9。 */
@media (max-width: 560px) {
  .fp-modal-mask.cfp-video[data-testid] {
    padding: 0;
  }
  .fp-modal-mask.cfp-video .fp-modal-card {
    width: 100%;
    height: auto;
    border-radius: 0;
  }
  .fp-modal-mask.cfp-video .fp-modal-card .fp-head {
    flex-wrap: nowrap;
    padding: 8px 12px;
  }
  .fp-modal-mask.cfp-video .fp-modal-card .fp-name {
    flex: 1 1 auto;
    min-width: 0;
    max-width: none;
  }
  .fp-modal-mask.cfp-video .fp-modal-card .fp-head .fp-btn {
    flex: none;
  }
  .fp-modal-mask.cfp-video .fp-modal-card .fp-body {
    flex: none;
    aspect-ratio: 16 / 9;
    padding: 0;
    overflow: hidden;
  }
  .fp-modal-mask.cfp-video .fp-modal-card .fp-media-wrap.video {
    min-height: 0;
    border-radius: 0;
  }
}
</style>
