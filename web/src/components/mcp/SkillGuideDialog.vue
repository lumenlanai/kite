<script setup lang="ts">
// 「使用说明」弹框：Skill 正文按 Markdown 渲染；底部「用到的工具」逐个带「现在对我能不能用」的状态胶囊。
// Skill 可能来自组织或团队：正文照常经过全站统一的清洗（脚本、事件属性一概剥除）再渲染。
import { onMounted, ref } from 'vue'
import { t } from '../../i18n'
import { mcpApi } from '../../api/mcpServicesApi'
import type { SkillDetail, SkillView } from '../../api/mcpServices'
import MarkdownRenderer from '../MarkdownRenderer.vue'
import { TOOL_MINE_KEY, toolTone } from './mcpLabels'

const props = defineProps<{ skill: SkillView }>()
const emit = defineEmits<{ close: [] }>()

const detail = ref<SkillDetail | null>(null)
const failed = ref(false)
onMounted(async () => {
  try {
    detail.value = await mcpApi.skill(props.skill.id)
  } catch {
    failed.value = true
  }
})
</script>

<template>
  <div class="sgd-mask" data-testid="skill-guide-mask" @click.self="emit('close')" @keydown.esc="emit('close')">
    <div class="sgd" role="dialog" aria-modal="true" aria-labelledby="sgd-title" data-testid="skill-guide-dialog">
      <header class="sgd-head">
        <h2 id="sgd-title">{{ t('skl.guide.title') }} · {{ skill.title }}</h2>
        <button type="button" class="sgd-x" :aria-label="t('mcp.dlg.close')" data-testid="skill-guide-close" @click="emit('close')">✕</button>
      </header>
      <div class="sgd-body" data-testid="skill-guide-body">
        <p v-if="failed" class="sgd-state" role="alert">{{ t('mcp.err.generic') }}</p>
        <p v-else-if="!detail" class="sgd-state" role="status">{{ t('skl.guide.loading') }}</p>
        <MarkdownRenderer v-else :text="detail.body" variant="doc" />
      </div>
      <section class="sgd-tools" data-testid="skill-guide-tools">
        <h3>{{ t('skl.guide.tools') }}</h3>
        <ul v-if="skill.toolRefs.length">
          <li v-for="r in skill.toolRefs" :key="r.ref">
            <span class="sgd-ref">{{ r.ref }}</span>
            <span class="sgd-pill" :data-tone="toolTone(r.mine)" data-testid="skill-tool-pill">{{ t(TOOL_MINE_KEY[r.mine]) }}</span>
          </li>
        </ul>
        <p v-else class="sgd-none">{{ t('skl.guide.noTools') }}</p>
      </section>
    </div>
  </div>
</template>

<style scoped>
.sgd-mask { position: fixed; inset: 0; z-index: var(--z-confirm); display: flex; align-items: center; justify-content: center; padding: 20px; background: rgba(var(--mask-rgb), .4); }
.sgd { display: flex; flex-direction: column; box-sizing: border-box; width: min(640px, 100%); height: min(640px, calc(100dvh - 40px)); padding: 22px 24px 20px; color: var(--ink); background: var(--paper-2); border: 1px solid var(--line); border-radius: 16px; box-shadow: 0 24px 60px -16px rgba(var(--shadow-rgb), .4); }
.sgd-head { flex: none; display: flex; align-items: center; gap: 10px; }
.sgd-head h2 { flex: 1; min-width: 0; margin: 0; font-size: 18px; font-weight: 600; line-height: 1.35; overflow-wrap: anywhere; }
.sgd-x { flex: none; width: 28px; height: 28px; font: inherit; font-size: 14px; color: var(--ink-2); background: transparent; border: 0; border-radius: 8px; cursor: pointer; }
.sgd-x:hover { background: var(--paper-3); }
.sgd-body { flex: 1 1 auto; min-height: 0; margin-top: 12px; overflow-y: auto; overscroll-behavior: contain; }
.sgd-state { margin: 0; font-size: 13px; color: var(--ink-2); }
.sgd-tools { flex: none; margin-top: 12px; padding-top: 10px; border-top: 1px solid var(--line-2); max-height: 30%; overflow-y: auto; }
.sgd-tools h3 { margin: 0 0 6px; font-size: 12.5px; font-weight: 600; color: var(--ink-2); }
.sgd-tools ul { list-style: none; margin: 0; padding: 0; display: grid; gap: 6px; }
.sgd-tools li { display: flex; flex-wrap: wrap; align-items: center; gap: 4px 10px; }
.sgd-ref { font-family: var(--mono); font-size: 12.5px; overflow-wrap: anywhere; }
.sgd-pill { padding: 1px 9px; font-size: 12px; border-radius: 999px; color: var(--ink-2); background: var(--paper-3); white-space: nowrap; }
.sgd-pill[data-tone='ok'] { color: var(--teal-ink); background: var(--teal-wash); }
.sgd-pill[data-tone='warn'] { color: var(--gold-ink); background: var(--gold-wash); }
.sgd-pill[data-tone='bad'] { color: var(--vermilion); background: var(--verm-wash); }
.sgd-none { margin: 0; font-size: 12.5px; color: var(--ink-faint); }
@media (max-width: 640px) {
  .sgd-mask { align-items: flex-end; padding: 0; }
  .sgd { width: 100vw; height: 92dvh; border-radius: 16px 16px 0 0; padding: 18px 16px calc(16px + env(safe-area-inset-bottom, 0px)); }
}
</style>
