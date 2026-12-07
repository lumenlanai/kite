<script setup lang="ts">
// 「在当前页弹框」的统一挂载点（弹框规范）：挂在 App 桌面分支、与设置弹框同级。
// 开合只看 routeDialogs store——站内入口直接调 open()，旧地址 / 深链经 App.vue 承接 ?dialog= 再调 open()。
import { defineAsyncComponent } from 'vue'
import SharesDialog from './SharesDialog.vue'
import AgentKeyHost from './keytail/AgentKeyHost.vue'
import { useRouteDialogsStore } from '../stores/routeDialogs'
import { SURFACE, surfaceComponent } from '@lumenlanai/kite-web/surface'

// 「等你决定」弹框按需加载：首屏不为它多背一份代码（它原来是一页懒加载的路由，这里保持同样的分包）。
const WaitingDialog = defineAsyncComponent(() => import('./agentloop/WaitingDialog.vue'))
const dialogs = useRouteDialogsStore()
// 密钥请求的粘贴框由版本给，没有就不挂。
const SecretRequestHost = surfaceComponent(SURFACE.secretRequestDialog)
</script>

<template>
  <WaitingDialog v-if="dialogs.active === 'waiting'" />
  <SharesDialog :open="dialogs.active === 'shares'" @close="dialogs.close()" />
  <!-- 密钥请求的粘贴框：牌堆里的卡、推送深链共用这一个（牌堆先关、再开它，不同时开两个 modal）。 -->
  <component :is="SecretRequestHost" v-if="SecretRequestHost" />
  <!-- DeepSeek 密钥的填写 / 更换框：机器设置、换模型小卡、新建会话、失败消息都开这一个。 -->
  <AgentKeyHost />
</template>
