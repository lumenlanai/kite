<script setup lang="ts">
// 「填写 / 更换 DeepSeek 密钥」的唯一落点：机器设置、换模型小卡、新建会话、会话里的失败消息，点「填写密钥」「更换」都开这一个框。
// 框由版本在插槽 agentKey.fill 给（公网：密钥保管应用里的填写框）；没人给就用核心自带的输入框（AgentKeyFill）。
// 框返回的结果只用来关框，状态以 keySupport 为准：关框后重新读一次，relay 的快照跟上之前先按读到的显示。
// done 带 false 表示这次没写进去（只需读回），打开框的地方给的「已保存」回调不调；不带参数（公网密钥保管应用框只在保存后才回）按已保存。
import { storeToRefs } from 'pinia'
import { SURFACE, surfaceComponent } from '@lumenlanai/kite-web/surface'
import AgentKeyFill from '../agentKey/AgentKeyFill.vue'
import { useAgentKeyStore } from '../../stores/agentKey'

const store = useAgentKeyStore()
const { dialog } = storeToRefs(store)
const Fill = surfaceComponent(SURFACE.agentKeyFill, AgentKeyFill)
</script>

<template>
  <component :is="Fill" v-if="dialog" :agent="dialog.agent" :replace="dialog.intent === 'replace'" :expected="dialog.expected" :silent="dialog.silent" @close="store.closeDialog()" @done="store.onDialogDone($event)" />
</template>
