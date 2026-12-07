<script setup lang="ts">
// 会话右栏模块的统一折叠壳：同一套标题、箭头、
// 键盘可达的 button 语义与 aria-expanded/aria-controls。展开态由使用方控制，
// 这样“运行中默认收起”与“用户手动覆盖”只有一个真相源。
import ChevronIcon from './icons/ChevronIcon.vue'

const props = withDefaults(
  defineProps<{
    section: string
    title: string
    open?: boolean
  }>(),
  { open: true },
)

const emit = defineEmits<{
  (e: 'update:open', open: boolean): void
}>()

const bodyId = `session-aside-${props.section}-body`
</script>

<template>
  <section class="aside-section" :data-section="section">
    <div class="aside-section-head">
      <button
        type="button"
        class="aside-section-toggle"
        :aria-expanded="open ? 'true' : 'false'"
        :aria-controls="bodyId"
        @click="emit('update:open', !open)"
      >
        <span class="aside-section-title">{{ title }}</span>
        <span v-if="$slots.meta" class="aside-section-meta"><slot name="meta" /></span>
        <ChevronIcon :size="13" :dir="open ? 'down' : 'right'" />
      </button>
      <div v-if="$slots.actions" class="aside-section-actions"><slot name="actions" /></div>
    </div>
    <!-- body 始终存在，让 aria-controls 在收起态仍指向真实节点；v-show 不丢局部 UI 态。 -->
    <div v-show="open" :id="bodyId" class="aside-section-body">
      <slot />
    </div>
  </section>
</template>

<style scoped>
.aside-section {
  border-top: 1px solid var(--line);
}
.aside-section:first-child {
  border-top: none;
}
.aside-section-head {
  display: flex;
  align-items: center;
  gap: 4px;
  min-width: 0;
}
.aside-section-toggle {
  flex: 1 1 auto;
  min-width: 0;
  min-height: 36px;
  display: flex;
  align-items: center;
  gap: 7px;
  padding: 9px 2px;
  border: none;
  background: transparent;
  color: var(--ink-faint);
  font-family: inherit;
  cursor: pointer;
  text-align: left;
}
.aside-section-toggle:hover {
  color: var(--azure);
}
.aside-section-toggle:focus-visible {
  outline: 2px solid var(--azure-soft);
  outline-offset: -1px;
  border-radius: 6px;
}
.aside-section-title {
  flex: none;
  font-size: 11px;
  letter-spacing: 0.04em;
  text-transform: uppercase;
}
.aside-section-meta {
  margin-left: auto;
  min-width: 0;
  font-size: 11px;
  color: var(--ink-faint);
}
.aside-section-actions {
  flex: none;
  display: inline-flex;
  align-items: center;
}
.aside-section-body {
  padding: 0 2px 15px;
}
</style>
