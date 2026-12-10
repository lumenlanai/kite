<script setup lang="ts">
// 一台电脑上带密钥能力的那一家智能体的「密钥行」：一句话 + 按钮 + 可选模型。机器设置与「编码工具」弹框共用这一个，说法与按钮完全一致。
// 一键使用的云电脑不用密钥，这一行写「一键使用，不需要密钥」，不给按钮。
// 本组件只读这一家的 keySupport / keyResult，点按钮走密钥仓库；「更新云鸢」交给外面。
import { computed } from 'vue'
import AgentKeyNote from './AgentKeyNote.vue'
import AgentKeyStopNote from './AgentKeyStopNote.vue'
import { modelsOf, projectKey } from './agentKeyRows'
import { useAgentKeyStore } from '../../stores/agentKey'
import type { MachineKeyActionName } from '../../wire/events'
import type { SupportedAgent } from '../../wire/view'

const props = defineProps<{ agent: SupportedAgent; machineId: string }>()
const emit = defineEmits<{ upgrade: [] }>()

const store = useAgentKeyStore()
const view = computed(() => projectKey(props.agent.keySupport?.agentKey, props.machineId, props.agent.keyResult))
const models = computed(() => (view.value.cell === 'none_needed' ? null : modelsOf(props.agent)))
const stopped = computed(() => store.stoppedNoteFor(props.agent.keySupport?.agentKey))

function onAction(a: MachineKeyActionName) {
  if (a === 'update') return emit('upgrade')
  store.handle(a, { agent: props.agent.name, machineId: props.machineId, support: props.agent.keySupport })
}
</script>

<template>
  <div class="akr" :data-testid="`agent-key-row-${agent.name}`">
    <AgentKeyStopNote v-if="stopped" :agent="agent.name" :failed="stopped === 'failed'" />
    <AgentKeyNote :agent="agent.name" :view="view" :models="models" variant="row" @action="onAction" />
  </div>
</template>
