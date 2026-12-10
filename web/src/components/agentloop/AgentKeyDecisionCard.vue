<script setup lang="ts">
// 智能体请你填写 / 更换、或停止使用 DeepSeek 密钥的那张卡（kind=agent_key.fill / agent_key.stop）。
// 画法在 AgentKeyCard；这里只接数据与操作：填写卡里直接是填写表单（版本在插槽 agentKey.fill 给的，没人给就是核心自带的输入框），停止卡点一下就停。
// 终态（已完成 / 已拒绝 / 已过期 / 已被取代）原位说一句结果，点「知道了」才收起，不会自动再发一张新卡。
import { computed } from 'vue'
import AgentKeyCard from '../agentKey/AgentKeyCard.vue'
import AgentKeyStopNote from '../agentKey/AgentKeyStopNote.vue'
import AgentKeyFill from '../agentKey/AgentKeyFill.vue'
import { SURFACE, surfaceComponent } from '@lumenlanai/kite-web/surface'
import { useDecisionsStore } from '../../stores/decisions'
import { agoText } from '../../util/agoText'
import type { DecisionView } from '../../wire/events'

const props = defineProps<{ decision: DecisionView }>()
const decisions = useDecisionsStore()

const d = computed(() => props.decision)
const ak = computed(() => d.value.agentKey!)
const kind = computed(() => (ak.value.kind === 'agent_key.stop' ? 'stop' : 'fill'))
const asker = computed(() => d.value.asker?.name?.trim() || '')
const ago = computed(() => agoText(d.value.createdAt))
// 卡面以 agentKey.status 为准；服务端只翻了外层状态（到期 / 被撤下）而这里还写着待处理时，按外层说。
const state = computed(() => {
  if (ak.value.status !== 'pending') return ak.value.status
  if (d.value.status === 'expired') return 'expired' as const
  if (d.value.status === 'withdrawn') return 'superseded' as const
  return 'pending' as const
})
const acting = computed(() => decisions.agentKeyActing[d.value.id] ?? '')
const stopFailed = computed(() => !!decisions.agentKeyStopFailed[d.value.id])
const Fill = surfaceComponent(SURFACE.agentKeyFill, AgentKeyFill)
</script>

<template>
  <AgentKeyCard
    :agent="ak.agent"
    :kind="kind"
    :intent="ak.intent"
    :state="state"
    :asker="asker"
    :ago="ago"
    :computers="ak.affectedMachineCount ?? 0"
    :busy="!!acting"
    @stop="decisions.stopAgentKeyCard(d.id)"
    @keep="decisions.declineAgentKeyCard(d.id)"
    @decline="decisions.declineAgentKeyCard(d.id)"
    @ack="decisions.acknowledge(d.id)"
  >
    <template #frame>
      <component :is="Fill" embedded :agent="ak.agent" :replace="ak.intent === 'replace'" :decision-id="d.id" @done="decisions.confirmAgentKeyFill(d.id)" />
    </template>
    <template v-if="stopFailed" #notice>
      <AgentKeyStopNote :agent="ak.agent" failed />
    </template>
  </AgentKeyCard>
</template>
