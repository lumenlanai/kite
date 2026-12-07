<script setup lang="ts">
// 「交付」弹框：点交付区打开。列出这条行动收到的交付（不含裁定与调试页），新的在前，分页加载；表头不动，只在表格体内滚动。
import { computed, ref } from 'vue'
import type { Delivery } from './sceneModel'
import SceneDialog from './SceneDialog.vue'
import { t, type MessageKey } from '../../../i18n'
import { agoText } from '../../../util/agoText'

const props = defineProps<{ deliveries: Delivery[] }>()
const emit = defineEmits<{ close: [] }>()
const PAGE = 20
const shown = ref(PAGE)
const rows = computed(() => [...props.deliveries].reverse().slice(0, shown.value))
const more = computed(() => Math.max(0, props.deliveries.length - shown.value))
const stateText = (d: Delivery) => t(`actionCodename.scene.deliveries.state.${d.state}` as MessageKey)
</script>

<template>
  <SceneDialog :title="t('actionCodename.scene.deliveries.dialog')" testid="scene-deliveries-dialog" @close="emit('close')">
    <p v-if="!deliveries.length" class="scene-faint">{{ t('actionCodename.scene.deliveries.empty') }}</p>
    <div v-else class="scene-table" role="table">
      <div class="scene-trow scene-trow-head" role="row">
        <span role="columnheader">{{ t('actionCodename.scene.deliveries.colLane') }}</span>
        <span role="columnheader">{{ t('actionCodename.scene.deliveries.colState') }}</span>
        <span role="columnheader">{{ t('actionCodename.scene.deliveries.colTime') }}</span>
      </div>
      <div class="scene-table-body">
        <div v-for="d in rows" :key="d.id" class="scene-trow" role="row" :data-state="d.state" data-testid="scene-delivery-row">
          <span role="cell">{{ d.laneKey || '—' }}</span>
          <span role="cell">{{ stateText(d) }}</span>
          <span role="cell">{{ d.at ? agoText(new Date(d.at).toISOString()) : '' }}</span>
        </div>
        <button v-if="more" type="button" class="scene-link" data-testid="scene-deliveries-more" @click="shown += PAGE">{{ t('actionCodename.scene.deliveries.more', { n: more }) }}</button>
      </div>
    </div>
  </SceneDialog>
</template>
