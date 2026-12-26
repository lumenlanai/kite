<script setup lang="ts">
// 这一次用的步骤内容，和上一版比改了什么。打开弹框才取。
import { KDialog, KFailed, KTag } from '../../packages/kite-app-ui/src'
import { lt, t } from './i18n'
import { useBlock } from './live'
import type { FlowContent, ReleaseSource } from './types'
import { sayOf } from './view'

const props = defineProps<{ runId: string; source: ReleaseSource }>()
const emit = defineEmits<{ close: [] }>()
// 运行开始后步骤不会再变，不跟着更新重取
const { data, failed, reload } = useBlock<FlowContent>(props.source, () => props.runId, () => props.source.flow(props.runId), () => false)
const change = (id: string) => data.value?.diff?.steps.find((s) => s.stepId === id)
</script>

<template>
  <div class="release-wide">
    <KDialog open :title="t('release.content')" :close-label="t('release.close')" @close="emit('close')">
      <div class="release-content">
        <KFailed v-if="failed" :message="sayOf(failed, 'release.failed')" :retry-label="t('release.reload')" @retry="reload()" />
        <div v-else-if="!data" class="release-loading" role="status">{{ t('release.loading') }}</div>
        <template v-else>
          <ol>
            <li v-for="s in data.version.definition.steps" :key="s.id">{{ lt(s.label) }} <KTag v-if="change(s.id)" small tone="info">{{ t(`release.content.${change(s.id)!.change}`) }}</KTag></li>
          </ol>
          <p v-for="s in data.diff?.steps.filter((x) => x.change === 'removed') ?? []" :key="s.stepId">{{ lt(s.label) }} <KTag small>{{ t('release.content.removed') }}</KTag></p>
          <section v-for="s in data.diff?.scripts ?? []" :key="s.path"><b>{{ s.path }}</b><pre>{{ s.patch }}</pre></section>
        </template>
      </div>
    </KDialog>
  </div>
</template>
