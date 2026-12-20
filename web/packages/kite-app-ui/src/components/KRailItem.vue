<script setup lang="ts">
// 左栏条目：挂在竖线上；右侧可放计数或状态胶囊（或自己的内容），下面可带一行副行。
// selectable 为 false 时只是一行说明（右侧可放自己的按钮），不参与选中。
import { computed, inject } from 'vue'
import { NO_RAIL, RAIL_KEY } from './railContext'
import KTag from './KTag.vue'

const props = withDefaults(defineProps<{
  value: string
  count?: number | string
  tag?: string
  tone?: 'ok' | 'warn' | 'bad' | 'info' | 'neutral'
  meta?: string
  selectable?: boolean
}>(), { selectable: true })
const emit = defineEmits<{ select: [key: string] }>()

const rail = inject(RAIL_KEY, NO_RAIL)
const on = computed(() => props.selectable && rail.active.value === props.value)
function pick() {
  if (!props.selectable) return
  rail.select(props.value)
  emit('select', props.value)
}
</script>

<template>
  <component
    :is="selectable ? 'button' : 'div'" class="k-rail-item" :class="{ 'is-on': on, 'is-off': !selectable }"
    :type="selectable ? 'button' : undefined" :data-key="value" data-testid="k-rail-item" :aria-current="on ? 'true' : undefined" @click="pick"
  >
    <span class="k-rail-name">
      <b><slot /></b>
      <span v-if="count !== undefined || tag || $slots.trail" class="k-rail-trail">
        <slot name="trail" />
        <KTag v-if="tag" :tone="tone" small>{{ tag }}</KTag>
        <span v-if="count !== undefined" class="k-rail-cnt">{{ count }}</span>
      </span>
    </span>
    <span v-if="meta || $slots.meta" class="k-rail-meta"><slot name="meta">{{ meta }}</slot></span>
  </component>
</template>
