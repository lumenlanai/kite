<script setup lang="ts">
// 智能体预览出来、等你本人确认的「MCP 服务变更」那张卡（kind=mcp_change）。
// 登记卡与删除卡列出完整服务地址、登录方式、归属、发布范围、工具及其设定；删除卡写明将删除多少位成员的绑定。
import { computed } from 'vue'
import { locale, t, tn, type MessageKey } from '../../i18n'
import type { MCPChangeView, MCPLimitValues } from '../../api/mcpServices'
import type { DecisionView, MCPChangeTool, MCPSource } from '../../wire/events'
import { SOURCE_KEY, foldNames } from './mcpLabels'
import ChangeCardShell from './ChangeCardShell.vue'
import PhraseText from '../PhraseText.vue'

const props = defineProps<{ decision: DecisionView }>()
const c = computed(() => props.decision.mcpChange as MCPChangeView)

const OPS = ['set_limits', 'set_egress', 'create', 'update', 'enable', 'disable', 'delete', 'refresh', 'disconnect', 'publish', 'grant_tool', 'revoke_tool', 'revoke_member', 'restore_member']
const join = (xs: string[]) => xs.join(locale.value === 'zh' ? '、' : ', ')
const audience = computed(() => join((c.value.audience ?? []).map((a) => (a === '*' ? t('mcpc.f.audienceAll') : a))))
// 指定成员只显示名字（预览里没有成员 id）；人多时折叠成「张三、李四等 12 人」，完整名单放 title。
const sep = computed(() => (locale.value === 'zh' ? '、' : ', '))
const members = computed(() => c.value.audienceMembers ?? [])
const membersText = computed(() => foldNames(members.value, sep.value))
const membersFull = computed(() => members.value.join(sep.value))
// 标题句里的发布对象：团队串 + 折叠后的成员串，只发给成员时不留空。
const titleAudience = computed(() => [audience.value, membersText.value].filter(Boolean).join(sep.value))
// 指定成员发布时被覆盖的同名团队服务：最多列 3 组，其余合成一行。
const SHADOW_LIST = 3
const shadowRows = computed(() => (c.value.shadowMembers ?? []).slice(0, SHADOW_LIST).map((x) => tn('mcp.dlg.shadowMembers', x.count, { team: x.team, count: x.count })))
const shadowMore = computed(() => {
  const rest = (c.value.shadowMembers ?? []).slice(SHADOW_LIST)
  return rest.length ? tn('mcp.dlg.shadowMembersMore', rest.length, { teams: rest.length, count: rest.reduce((n, x) => n + x.count, 0) }) : ''
})
const question = computed(() => {
  const x = c.value
  const asker = props.decision.asker?.name?.trim() || t('mcpc.someone')
  const key = (OPS.includes(x.op) ? `mcpc.q.${x.op}` : 'mcpc.q.other') as MessageKey
  return t(key, { asker, name: x.displayName || x.name, member: x.member ?? '', tool: x.tool ?? '', audience: titleAudience.value })
})
// 调用上限变更：不是某个服务的变更，不渲染服务字段区（地址、登录方式、归属、发布范围、成员、工具、将覆盖），标题也换成「调用上限变更」。
const isLimits = computed(() => c.value.op === 'set_limits' && !!c.value.limits)
const LIMIT_KEYS: (keyof MCPLimitValues)[] = ['maxUserServices', 'bindingCallsPerMin', 'userCallsPerMin', 'userCallsPerDay']
const limitText = (n: number) => (n === 0 ? t('mcp.limits.noLimit') : String(n))
const limitRows = computed(() => {
  const l = c.value.limits
  if (!l) return []
  return LIMIT_KEYS.map((k) => ({ key: k, name: t(`mcp.limits.f.${k}` as 'mcp.limits.f.maxUserServices'), before: limitText(l.before[k]), after: limitText(l.after[k]), same: l.before[k] === l.after[k], suggested: t('mcp.limits.suggested', { n: l.recommended[k] }), sugN: String(l.recommended[k]) }))
})
// 从哪里访问：空 = 云鸢。
const via = (m?: string) => m || t('mcpc.f.egressCloud')
const showEgress = computed(() => c.value.op === 'set_egress' || (c.value.op === 'create' && c.value.scope === 'user'))
const egressText = computed(() => {
  const e = c.value.egress
  return c.value.op === 'set_egress' ? t('mcpc.f.egressMove', { before: via(e?.before), after: via(e?.machine) }) : via(e?.machine)
})
const hostsText = computed(() => join(c.value.extraHosts ?? []))
// 归属与列表同一套叫法「我的 / 团队 / 组织」，走文案目录（英文界面不出中文），不显示团队名。
const ownerText = computed(() => (c.value.scope in SOURCE_KEY ? t(SOURCE_KEY[c.value.scope as MCPSource]) : c.value.scopeName))
const deletesText = computed(() => {
  const x = c.value.deletes
  if (!x) return ''
  return tn('mcpc.deletes.bindings', x.bindings) + (x.grants > 0 ? (locale.value === 'zh' ? '，' : ', ') + tn('mcpc.deletes.grants', x.grants) : '')
})
const authText = computed(() => (c.value.authKind ? t(`mcp.dlg.auth.${c.value.authKind}` as 'mcp.dlg.auth.none') : ''))
// 登记预览检查通过后的去向（经电脑访问的预览是确认后才检查，不显示）：每位成员要先绑定自己的账号 / 组织层的服务去设发布范围。
const outcomeText = computed(() => {
  const x = c.value
  if (x.op !== 'create' || x.checkAfterConfirm || !x.outcome) return ''
  if (x.outcome === 'member_binding') return t('mcp.dlg.outcome.binding')
  return x.scope === 'org' ? t('mcp.dlg.outcome.readyOrg') : ''
})
const accessText = (a: string) => (['open', 'grant', 'blocked'].includes(a) ? t(`mcp.dlg.access.${a}` as 'mcp.dlg.access.open') : a)
const changed = (x: MCPChangeTool) => !!x.before && (x.before.access !== x.access || x.before.readOnly !== x.readOnly)
const was = (x: MCPChangeTool) => t('mcpc.f.was', { was: `${accessText(x.before!.access)}${x.before!.readOnly ? ` · ${t('mcp.readonly')}` : ''}` })
</script>

<template>
  <ChangeCardShell :decision="decision" kind="mcp" :title="isLimits ? t('mcpc.title.limits') : t('mcpc.title')" :question="question" :result="c.result">
    <!-- 调用上限变更：四行一张小表（设置项 · 现在 · 改为 · 推荐）；没改的行「改为」写「不变」并灰显，改了的行加粗。 -->
    <table v-if="isLimits" class="mcd-ltab" data-testid="mcd-limits">
      <thead><tr><th>{{ t('mcpc.l.item') }}</th><th>{{ t('mcpc.l.now') }}</th><th>{{ t('mcpc.l.to') }}</th><th>{{ t('mcpc.l.sug') }}</th></tr></thead>
      <tbody>
        <tr v-for="r in limitRows" :key="r.key" :class="{ 'mcd-same': r.same }" :data-testid="`mcd-limit-${r.key}`">
          <td class="mcd-lname"><PhraseText :text="r.name" /></td><td>{{ r.before }}</td><td class="mcd-to">{{ r.same ? t('mcpc.l.same') : r.after }}</td><td class="mcd-sug">{{ r.sugN }}</td>
        </tr>
      </tbody>
    </table>
    <template v-else>
    <dl class="mcd">
      <template v-if="c.endpoint"><dt>{{ t('mcpc.f.endpoint') }}</dt><dd class="mcd-mono" data-testid="mcd-endpoint">{{ c.endpoint }}</dd></template>
      <template v-if="showEgress"><dt>{{ t('mcpc.f.egress') }}</dt><dd data-testid="mcd-egress">{{ egressText }}</dd></template>
      <template v-if="c.checkAfterConfirm"><dt>{{ t('mcpc.f.auth') }}</dt><dd data-testid="mcd-auth">{{ t('mcpc.f.checkAfterShort') }}</dd></template>
      <template v-else-if="authText"><dt>{{ t('mcpc.f.auth') }}</dt><dd data-testid="mcd-auth">{{ authText }}</dd></template>
      <dt>{{ t('mcpc.f.owner') }}</dt><dd data-testid="mcd-owner">{{ ownerText }}</dd>
      <template v-if="c.audience?.length"><dt>{{ t('mcpc.f.audience') }}</dt><dd data-testid="mcd-audience">{{ audience }}</dd></template>
      <template v-if="members.length"><dt>{{ t('mcpc.f.audienceMembers') }}</dt><dd class="mcd-fold" :title="membersFull" data-testid="mcd-audience-members">{{ membersText }}</dd></template>
      <template v-if="c.member"><dt>{{ t('mcpc.f.member') }}</dt><dd>{{ c.member }}</dd></template>
      <template v-if="c.tool"><dt>{{ t('mcpc.f.tool') }}</dt><dd class="mcd-mono">{{ c.tool }}</dd></template>
    </dl>
    <section v-if="c.checkAfterConfirm" class="mcd-tools" data-testid="mcd-tools">
      <h4>{{ t('mcpc.f.tools') }}</h4>
      <p class="mcd-note"><PhraseText :text="t('mcpc.f.checkAfter')" /></p>
    </section>
    <section v-else-if="c.tools?.length" class="mcd-tools" data-testid="mcd-tools">
      <h4>{{ t('mcpc.f.tools') }}</h4>
      <ul>
        <li v-for="x in c.tools" :key="x.name">
          <span class="mcd-mono">{{ x.name }}</span>
          <span class="mcd-tag">{{ accessText(x.access) }}</span>
          <span v-if="x.readOnly" class="mcd-tag">{{ t('mcp.readonly') }}</span>
          <span v-if="changed(x)" class="mcd-was">{{ was(x) }}</span>
        </li>
      </ul>
    </section>
    <p v-if="outcomeText" class="mcd-note" data-testid="mcd-outcome"><PhraseText :text="outcomeText" /></p>
    <!-- 需要你留意的几件事收在一处、放在最后，确认前最后一眼看到。 -->
    <ul v-if="c.op === 'set_egress' || c.extraHosts?.length || c.egress?.plain || c.shadows?.length || c.shadowMembers?.length || (c.deletes && c.op !== 'set_egress')" class="mcd-attn" data-testid="mcd-attn">
      <li v-if="c.op === 'set_egress'" data-testid="mcd-unbind"><PhraseText :text="t('mcpc.f.egressUnbind')" /></li>
      <li v-if="c.egress?.plain" data-testid="mcd-plain"><PhraseText :text="t('mcpc.f.plain')" /></li>
      <li v-if="c.extraHosts?.length" data-testid="mcd-extra"><PhraseText :text="t('mcpc.f.extra', { hosts: hostsText })" /></li>
      <li v-for="team in c.shadows ?? []" :key="team" data-testid="mcd-shadows"><PhraseText :text="t('mcp.dlg.shadows', { team })" /></li>
      <li v-for="(line, i) in shadowRows" :key="`m${i}`" data-testid="mcd-shadow-members"><PhraseText :text="line" /></li>
      <li v-if="shadowMore" data-testid="mcd-shadow-members-more"><PhraseText :text="shadowMore" /></li>
      <li v-if="c.deletes && c.op !== 'set_egress'" data-testid="mcd-deletes"><PhraseText :text="deletesText" /></li>
    </ul>
    </template>
  </ChangeCardShell>
</template>

<style scoped>
.mcd { margin: 0; display: grid; grid-template-columns: auto minmax(0, 1fr); gap: 4px 12px; }
.mcd dt { color: var(--ink-faint); white-space: nowrap; }
.mcd dd { margin: 0; color: var(--ink-2); overflow-wrap: anywhere; }
.mcd-mono { font-family: var(--mono); font-size: 12px; }
.mcd .mcd-fold { white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.mcd-lname { min-width: 0; overflow-wrap: anywhere; }
.mcd-ltab { width: 100%; border-collapse: collapse; font-size: 12.5px; line-height: 18px; }
.mcd-ltab th { padding: 0 0 6px; font-size: 11.5px; font-weight: 500; color: var(--ink-faint); text-align: left; white-space: nowrap; }
.mcd-ltab td { padding: 4px 0; border-top: 1px solid var(--line-2); color: var(--ink); vertical-align: top; }
.mcd-ltab th + th, .mcd-ltab td + td { padding-left: 12px; text-align: right; white-space: nowrap; }
.mcd-ltab .mcd-to { font-weight: 600; }
.mcd-ltab .mcd-same td, .mcd-ltab .mcd-same .mcd-to { color: var(--ink-faint); font-weight: 400; }
.mcd-ltab .mcd-sug { color: var(--ink-faint); }
.mcd-attn { margin: 10px 0 0; padding: 8px 10px 8px 24px; list-style: disc; color: var(--gold-ink); background: var(--gold-wash); border-radius: 8px; display: grid; gap: 2px; overflow-wrap: anywhere; }
.mcd-note { margin: 8px 0 0; color: var(--ink-2); overflow-wrap: anywhere; text-wrap: pretty; line-break: strict; }
.mcd-warn { margin: 8px 0 0; color: var(--gold-ink); overflow-wrap: anywhere; }
.mcd-tools { margin-top: 8px; }
.mcd-tools h4 { margin: 0 0 4px; font-size: 12px; font-weight: 600; color: var(--ink-faint); }
.mcd-tools ul { list-style: none; margin: 0; padding: 0; display: grid; gap: 4px; }
.mcd-tools li { display: flex; flex-wrap: wrap; align-items: baseline; gap: 2px 8px; }
.mcd-tag { padding: 0 7px; font-size: 11.5px; color: var(--ink-2); background: var(--paper-3); border-radius: 4px; }
.mcd-was { font-size: 11.5px; color: var(--ink-faint); }
</style>
