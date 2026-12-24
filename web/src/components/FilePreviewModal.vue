<script setup lang="ts">
/**
 * 文件预览弹框的壳：遮罩 + 居中大卡 + Esc / 点遮罩关闭 + 未保存改动守卫。
 *
 * 🔴 抽出来是因为它现在有**两个宿主**：机器文件（FileDrawer）与会话临时文件（SessionFilePanel）。
 * 壳留在其中一个宿主里，另一个就只能把这段样式和这几个守卫再抄一遍——
 * 而「样式、弹框、背景、方案都是现成的，为什么要另起炉灶」正是这次要修的那句反馈。
 *
 * 壳只管开关与守卫，内容一律交给 FilePreview：**两条来源看到的是同一个预览器**。
 */
import { onBeforeUnmount, onMounted, ref } from 'vue'
import FilePreview from './FilePreview.vue'
import type { GroupFileRef } from '../api/groupFiles'
import type { ActionFilePreview } from '../api/actionFilePreview'
import { isEditableTarget } from '../util/clipboard'

defineProps<{
  name: string
  /** 机器文件那一路。 */
  machineId?: string
  root?: string
  relPath?: string
  /** 会话临时文件那一路（字节在对象存储上，不可编辑）。 */
  sessionFile?: { sessionId: string; fileRef: string; size: number }
  /** 群文件那一路（纪要等，按版本只读）。 */
  groupFile?: GroupFileRef
  /** 会话文件那一路（按版本只读）。 */
  actionFile?: ActionFilePreview
  /** 对话里某段完整输出（只读文本，翻页取）。 */
  convBody?: { sessionId: string; blobId: string; bytes: number }
  /** 打不开时文件卡上的「下载」（宿主各自的下载动作）。 */
  download?: () => void
  /** 视频：宿主已有的播放地址、是否自动播放、播放器拿到元数据后的回报（透传给 FilePreview）。 */
  mediaUrl?: string
  autoplay?: boolean
  onMediaReady?: (url: string, obtainedAt: number, durationMs?: number) => void
}>()
/** blocked：有未保存改动、这次关闭被挡下了。宿主自己决定怎么提示（行内 flash / toast）。 */
const emit = defineEmits<{ close: []; blocked: [] }>()

// 正文有未保存改动时不许「一下就关掉」——Esc / 点遮罩都改为诚实提示，
// 改动只能由保存或取消编辑处置。
const dirty = ref(false)
function guardClose(): boolean {
  if (!dirty.value) return true
  emit('blocked')
  return false
}
function requestClose() {
  if (guardClose()) emit('close')
}
/** 点遮罩（仅遮罩自身、非卡片内部）即关闭。 */
function onBackdrop(event: MouseEvent) {
  if (event.target === event.currentTarget) requestClose()
}
function onKeydown(event: KeyboardEvent) {
  if (event.key !== 'Escape') return
  // 编辑控件里的 Esc 归控件自己（正在打字时不该被容器抢走关掉整个弹框）。
  if (isEditableTarget(event.target)) return
  requestClose()
}
onMounted(() => window.addEventListener('keydown', onKeydown))
onBeforeUnmount(() => window.removeEventListener('keydown', onKeydown))
</script>

<template>
  <div class="fp-modal-mask" data-testid="file-preview-modal" @click="onBackdrop">
    <div class="fp-modal-card" role="dialog" aria-modal="true" :aria-label="name">
      <FilePreview
        :machine-id="machineId"
        :root="root"
        :rel-path="relPath"
        :name="name"
        :session-file="sessionFile"
        :group-file="groupFile"
        :action-file="actionFile"
        :conv-body="convBody"
        :download="download"
        :media-url="mediaUrl"
        :autoplay="autoplay"
        :on-media-ready="onMediaReady"
        @dirty="dirty = $event"
        @close="requestClose"
      >
        <template #actions><slot name="actions" /></template>
      </FilePreview>
    </div>
  </div>
</template>

<style scoped>
.fp-modal-mask {
  position: fixed;
  inset: 0;
  background: rgba(var(--mask-rgb), 0.4);
  z-index: var(--z-confirm);
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 20px;
}
/* 给定宽高 + flex column → FilePreview 的 height:100% 自然撑满、内部 .fp-body 滚动（FilePreview 零改动）。 */
.fp-modal-card {
  width: min(900px, 90vw);
  height: min(80vh, calc(100vh - 40px));
  background: var(--paper-2);
  border-radius: 14px;
  box-shadow: 0 24px 60px -16px rgba(var(--shadow-rgb), 0.4);
  display: flex;
  flex-direction: column;
  overflow: hidden;
}
</style>
