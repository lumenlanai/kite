<script setup lang="ts">
// 「添加电脑」的弹框外壳，单人版与团队版共用：宽 640px（窄屏 = 视口宽 − 32px），最高 100dvh − 32px，
// 主体是弹框里唯一的纵向滚动层；底部固定区放接入状态条与「关闭」，不随主体滚动。
// InstallSteps 经注入拿到底部固定区，把状态条放进去。
import { nextTick, onBeforeUnmount, onMounted, provide, ref } from 'vue'
import { pushLayer } from '../../util/layerStack'
import { t } from '../../i18n'
import { INSTALL_STATUS_TARGET } from './installSteps'

defineProps<{ title: string }>()
const emit = defineEmits<{ close: [] }>()

const panel = ref<HTMLElement | null>(null)
const statusHost = ref<HTMLElement | null>(null)
provide(INSTALL_STATUS_TARGET, statusHost)

let release: (() => void) | null = null
let returnFocus: HTMLElement | null = null
onMounted(() => {
  returnFocus = document.activeElement instanceof HTMLElement ? document.activeElement : null
  // 弹框类的层：Esc 只关最上面一层，所以开着「怎么排查」浮层时先收浮层。
  release = pushLayer({ inside: () => [panel.value], close: () => emit('close'), modal: true })
  void nextTick(() => panel.value?.focus())
})
onBeforeUnmount(() => {
  release?.()
  returnFocus?.focus?.()
})

function onMask(e: MouseEvent) {
  if (e.target === e.currentTarget) emit('close')
}
</script>

<template>
  <div class="isd-mask" data-testid="install-dialog-mask" @click="onMask">
    <div ref="panel" class="isd" role="dialog" aria-modal="true" :aria-label="title" tabindex="-1" data-testid="install-dialog">
      <header class="isd-head">
        <h3 class="isd-title">{{ title }}</h3>
        <button type="button" class="isd-x" :aria-label="t('common.close')" @click="emit('close')">✕</button>
      </header>
      <div class="isd-body" data-testid="install-dialog-body">
        <slot />
        <slot name="note" />
      </div>
      <footer class="isd-foot" data-testid="install-dialog-foot">
        <div ref="statusHost" class="isd-status"></div>
        <button type="button" class="isd-close" @click="emit('close')">{{ t('common.close') }}</button>
      </footer>
    </div>
  </div>
</template>

<style scoped>
.isd-mask {
  position: fixed;
  inset: 0;
  z-index: var(--z-drawer);
  display: flex;
  align-items: center;
  justify-content: center;
  box-sizing: border-box;
  padding: 16px;
  background: rgba(var(--mask-rgb), 0.4);
}
.isd {
  display: flex;
  flex-direction: column;
  box-sizing: border-box;
  width: min(640px, 100%);
  max-height: calc(100dvh - 32px);
  background: var(--paper-2);
  border-radius: 14px;
  box-shadow: 0 24px 60px -16px rgba(var(--shadow-rgb), 0.4);
  outline: none;
}
.isd-head {
  flex: none;
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  padding: 18px 24px 10px;
}
.isd-title {
  min-width: 0;
  margin: 0;
  font-size: 17px;
  font-weight: 600;
  color: var(--ink);
}
.isd-x {
  flex: none;
  width: 28px;
  height: 28px;
  font-size: 14px;
  color: var(--ink-2);
  background: none;
  border: none;
  border-radius: 6px;
  cursor: pointer;
  font-family: inherit;
}
.isd-x:hover {
  background: var(--paper-3);
}
/* 主体：弹框里唯一的纵向滚动层。 */
.isd-body {
  flex: 1 1 auto;
  min-height: 0;
  overflow-y: auto;
  padding: 0 24px 14px;
}
/* 底部固定区：状态条 + 关闭，定高、不随主体滚动。 */
.isd-foot {
  flex: none;
  display: flex;
  align-items: center;
  gap: 12px;
  padding: 10px 24px 14px;
  border-top: 1px solid var(--line);
}
.isd-status {
  flex: 1;
  min-width: 0;
  height: 38px;
}
.isd-close {
  flex: none;
  font-size: 13px;
  color: var(--ink);
  background: var(--paper);
  border: 1px solid var(--line);
  border-radius: 8px;
  padding: 6px 16px;
  cursor: pointer;
  font-family: inherit;
  white-space: nowrap;
}
.isd-close:hover {
  background: var(--paper-3);
}
@media (max-width: 599px) {
  .isd-head {
    padding: 16px 16px 8px;
  }
  .isd-body {
    padding: 0 16px 12px;
  }
  .isd-foot {
    padding: 10px 16px 12px;
  }
}
</style>
