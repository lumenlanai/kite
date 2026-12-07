<script setup lang="ts">
// 智能体预览出来、等你本人确认的「Skill 变更」那张卡（kind=skill_change）。
// 新建卡展示正文全文；修改卡左右（窄屏上下）对照改前改后全文；其余操作列出发布方式、团队与用到的工具。
import { computed } from 'vue'
import { locale, t, type MessageKey } from '../../i18n'
import type { DecisionView } from '../../wire/events'
import ChangeCardShell from './ChangeCardShell.vue'
import { foldNames } from './mcpLabels'

const props = defineProps<{ decision: DecisionView }>()
const c = computed(() => props.decision.skillChange!)

const OPS = ['create', 'update', 'enable', 'disable', 'delete', 'skill_publish', 'skill_team_enable', 'skill_team_disable']
const question = computed(() => {
  const x = c.value
  const asker = props.decision.asker?.name?.trim() || t('mcpc.someone')
  const key = (OPS.includes(x.op) ? `skc.q.${x.op}` : 'skc.q.other') as MessageKey
  return t(key, { asker, name: x.title || x.name, team: x.teamName ?? '' })
})
// 指定成员只显示名字；人多时折叠，完整名单放 title。
const sep = computed(() => (locale.value === 'zh' ? '、' : ', '))
const members = computed(() => c.value.audienceMembers ?? [])
const membersText = computed(() => foldNames(members.value, sep.value))
const publishText = computed(() => (c.value.publish === 'required' || c.value.publish === 'optional' ? t(`skc.f.publish.${c.value.publish}` as 'skc.f.publish.required') : c.value.publish ?? ''))
</script>

<template>
  <ChangeCardShell :decision="decision" kind="skill" :title="t('skc.title')" :question="question" :result="c.result">
    <dl class="skd">
      <dt>{{ t('mcpc.f.owner') }}</dt><dd data-testid="skd-owner">{{ c.scopeName }}</dd>
      <template v-if="c.teamName"><dt>{{ t('skc.f.team') }}</dt><dd>{{ c.teamName }}</dd></template>
      <template v-if="publishText"><dt>{{ t('skc.f.publish') }}</dt><dd data-testid="skd-publish">{{ publishText }}</dd></template>
      <template v-if="members.length"><dt>{{ t('mcpc.f.audienceMembers') }}</dt><dd class="skd-fold" :title="members.join(sep)" data-testid="skd-members">{{ membersText }}</dd></template>
      <template v-if="c.summary"><dt>{{ t('skc.f.summary') }}</dt><dd>{{ c.summary }}</dd></template>
      <template v-if="c.toolRefs?.length"><dt>{{ t('skc.f.tools') }}</dt><dd class="skd-mono" data-testid="skd-tools">{{ c.toolRefs.join('  ') }}</dd></template>
    </dl>
    <div v-if="c.bodyBefore !== undefined && c.body !== undefined" class="skd-diff" data-testid="skd-diff">
      <section><h4>{{ t('skc.f.before') }}</h4><pre data-testid="skd-before">{{ c.bodyBefore }}</pre></section>
      <section><h4>{{ t('skc.f.after') }}</h4><pre data-testid="skd-after">{{ c.body }}</pre></section>
    </div>
    <section v-else-if="c.body" class="skd-one">
      <h4>{{ t('skc.f.body') }}</h4>
      <pre data-testid="skd-body">{{ c.body }}</pre>
    </section>
  </ChangeCardShell>
</template>

<style scoped>
.skd { margin: 0; display: grid; grid-template-columns: auto minmax(0, 1fr); gap: 4px 12px; }
.skd dt { color: var(--ink-faint); white-space: nowrap; }
.skd dd { margin: 0; color: var(--ink-2); overflow-wrap: anywhere; }
.skd .skd-fold { white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.skd-mono { font-family: var(--mono); font-size: 12px; }
.skd h4 { margin: 0 0 4px; font-size: 12px; font-weight: 600; color: var(--ink-faint); }
.skd-one { margin-top: 8px; }
.skd-diff { margin-top: 8px; display: grid; grid-template-columns: minmax(0, 1fr) minmax(0, 1fr); gap: 10px; }
pre { margin: 0; padding: 8px 10px; white-space: pre-wrap; overflow-wrap: anywhere; font-family: var(--mono); font-size: 12px; line-height: 1.55; color: var(--ink-2); background: var(--paper-2); border: 1px solid var(--line-2); border-radius: 7px; }
@media (max-width: 640px) {
  .skd-diff { grid-template-columns: minmax(0, 1fr); }
}
</style>
