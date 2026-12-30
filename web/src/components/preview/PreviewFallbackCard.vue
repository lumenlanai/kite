<script setup lang="ts">
// 预览器里打不开时的文件卡：格式图标、文件名、格式 · 大小、一句说明、下载或重试。
// 图标与颜色复用格式表（public/icons/file/*.svg，不内联）；没有下载动作就不放按钮，不出现点了没反应的按钮。
import { computed } from 'vue'
import { t } from '../../i18n'
import type { MessageKey } from '../../i18n/messages'
import { colorOfFormat, fileFormatOf, iconOfFormat } from '../../util/fileFormat'
import { formatSize } from '../../util/attachmentKind'
import type { PreviewFailure } from '../../api/files'

const props = defineProps<{
  name: string
  size?: number
  state: PreviewFailure
  /** 过大态的上限（字节）。 */
  limit?: number
  /** 离线态的电脑名；没有就用不带名字的说法。 */
  machineName?: string
  /** 宿主给的另一句说明（会话临时文件已清理这类情形），给了就替代按状态的那句。 */
  message?: string
  /** 未装处理应用时目录里匹配到这个文件的应用。 */
  app?: { name: string; title: string }
  enable?: boolean
  installing?: boolean
  download?: () => void
}>()
const emit = defineEmits<{ retry: []; install: [] }>()

const format = computed(() => fileFormatOf(props.name))
const formatName = computed(() => t(`file.format.${format.value}` as MessageKey))
const sub = computed(() => [formatName.value, props.size ? formatSize(props.size) : ''].filter(Boolean).join(' · '))
const iconStyle = computed(() => {
  const dim = props.state === 'missing' || props.state === 'offline'
  return { '--src': `url(${iconOfFormat(format.value)})`, background: dim ? 'var(--ink-faint)' : colorOfFormat(format.value) }
})
const text = computed(() => {
  if (props.message) return props.message
  switch (props.state) {
    case 'tooLarge':
      return t('preview.state.tooLarge', { limit: formatSize(props.limit ?? 0), format: formatName.value })
    case 'unsupported':
      return t('preview.state.unsupported')
    case 'missing':
      return t('preview.state.missing')
    case 'offline':
      return props.machineName ? t('preview.state.offline', { name: props.machineName }) : t('preview.state.offlineNoName')
    case 'noStorage':
      return t('preview.state.noStorage')
    case 'retry':
      return t('preview.state.retry')
    case 'uninstalled':
      if (!props.app) return t('preview.state.unsupported')
      return props.enable ? t('preview.app.disabled', { app: props.app.title }) : t('preview.app.need', { app: props.app.title })
    case 'unsafe':
      return t('preview.err.unsafeArchive')
    case 'encrypted':
      return t('preview.err.encrypted')
    case 'timeout':
      return t('preview.err.timeout')
    case 'hostOutdated':
      return t('preview.err.hostOutdated')
    default:
      return t('preview.state.failed')
  }
})
// 文件已不在、电脑离线：下载同样取不到，不放下载；可以重试时重试是主按钮，下载并排作次按钮。
const canDownload = computed(() => !!props.download && !props.message && ['failed', 'tooLarge', 'unsupported', 'uninstalled', 'unsafe', 'encrypted', 'timeout', 'hostOutdated', 'retry'].includes(props.state))
const canRetry = computed(() => props.state === 'retry' && !props.message)
</script>

<template>
  <div class="pfc" :data-state="state" data-testid="preview-fallback">
    <i class="pfc-ic" :style="iconStyle" aria-hidden="true"></i>
    <div class="pfc-name" :title="name">{{ name }}</div>
    <div v-if="sub" class="pfc-sub">{{ sub }}</div>
    <p class="pfc-text" data-testid="preview-fallback-text">{{ text }}</p>
    <div v-if="state === 'uninstalled' && app" class="pfc-btns">
      <button type="button" class="pfc-btn" data-testid="preview-fallback-install" :disabled="installing" @click="emit('install')">{{ installing ? t(enable ? 'preview.app.enabling' : 'preview.app.installing') : t(enable ? 'preview.app.enable' : 'preview.app.install') }}</button>
      <button v-if="canDownload" type="button" class="pfc-btn ghost" data-testid="preview-fallback-download" @click="download?.()">{{ t('preview.download') }}</button>
    </div>
    <div v-else-if="canRetry" class="pfc-btns">
      <button type="button" class="pfc-btn" data-testid="preview-fallback-retry" @click="emit('retry')">{{ t('preview.retry') }}</button>
      <button v-if="canDownload" type="button" class="pfc-btn ghost" data-testid="preview-fallback-download" @click="download?.()">{{ t('preview.download') }}</button>
    </div>
    <button v-else-if="canDownload" type="button" class="pfc-btn" data-testid="preview-fallback-download" @click="download?.()">{{ t('preview.download') }}</button>
  </div>
</template>

<style scoped>
.pfc {
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 6px;
  width: min(420px, 100%);
  box-sizing: border-box;
  margin: 32px auto;
  padding: 28px 24px 24px;
  border: 1px solid var(--line);
  border-radius: 10px;
  background: var(--paper);
  text-align: center;
}
.pfc-ic {
  width: 48px;
  height: 48px;
  margin-bottom: 6px;
  mask: var(--src) center / contain no-repeat;
  -webkit-mask: var(--src) center / contain no-repeat;
}
.pfc-name {
  max-width: 100%;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  font-size: 13.5px;
  font-weight: 600;
  color: var(--ink);
}
.pfc-sub {
  font-size: 12px;
  color: var(--ink-faint);
  font-variant-numeric: tabular-nums;
}
.pfc-text {
  margin: 8px 0 4px;
  font-size: 12.5px;
  line-height: 1.6;
  color: var(--ink-2);
  text-wrap: pretty;
}
.pfc-btn {
  min-height: 40px;
  min-width: 120px;
  margin-top: 8px;
  padding: 0 20px;
  border: 1px solid var(--azure);
  border-radius: 6px;
  background: var(--azure);
  color: var(--on-accent);
  font-size: 13px;
  cursor: pointer;
}
.pfc-btn:hover:not(:disabled) {
  filter: brightness(1.06);
}
.pfc-btn:disabled {
  opacity: .6;
  cursor: progress;
}
.pfc-btns {
  display: flex;
  flex-wrap: wrap;
  justify-content: center;
  gap: 8px;
}
.pfc-btn.ghost {
  background: none;
  color: var(--azure);
}
@media (max-width: 520px) {
  .pfc {
    margin: 16px auto;
    padding: 24px 16px 16px;
  }
  .pfc-btn {
    width: 100%;
  }
}
</style>
