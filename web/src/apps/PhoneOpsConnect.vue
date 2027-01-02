<script setup lang="ts">
// 手机上从「去连接」卡过来（/apps/ops?connect=<目录号>&card=<卡号>）：不装应用界面，直接开云鸢自己的连接弹框。
// 这家还没有连接 → 开已选好这家的添加服务弹框（卡上带了智能体建议的凭据就一并预选）；
// 已有连接但没连好 → 开这条连接的换凭据弹框（不新建第二条）；已经连好 → 只弹一句提示并试连一次，由服务端结清卡。
import { onMounted, shallowRef } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import AddConnectionDialog from '../components/ops/AddConnectionDialog.vue'
import { opsApi, opsErrorText } from '../api/ops'
import { toast, toastError } from '../composables/useToast'
import { t } from '../i18n'
import { pluginsLink } from '../components/plugins/pluginsLink'
import { useDecisionsStore } from '../stores/decisions'
import { useRouteDialogsStore } from '../stores/routeDialogs'
import type { OpsCredentialRef } from '../api/mcpServices'
import type { OpsConnection } from '../wire/events'
import { finishMobileVisit } from '../util/mobileHandoff'

const route = useRoute()
const router = useRouter()
const decisions = useDecisionsStore()
const routeDialogs = useRouteDialogsStore()
const dialog = shallowRef<{ catalogId: string; credential?: OpsCredentialRef; replacement?: OpsConnection } | null>(null)

// 连好了回到「等你决定」；没连就关掉时只收起页面。
function backToWaiting(connected: boolean) {
  if (!finishMobileVisit() || !connected) return
  if (decisions.count + decisions.viewCount > 0) routeDialogs.open('waiting')
}

onMounted(async () => {
  const q = { ...route.query }
  const catalogId = typeof q.connect === 'string' ? q.connect : ''
  const card = typeof q.card === 'string' ? q.card : ''
  delete q.connect
  delete q.card
  void router.replace({ path: route.path, query: q })
  try {
    // 先只列名称：别家读得慢或读不到，都不该挡住这一家的弹框。
    const named = (await opsApi.overview({ probe: false })).find((c) => c.catalogId === catalogId && c.scope === 'user')
    const mine = named && (await opsApi.overview({ serviceId: named.serviceId })).find((c) => c.serviceId === named.serviceId)
    // 地址里只有卡号，凭据从卡的内容里取。
    const credential = decisions.items.find((d) => d.id === card)?.opsCall?.credential
    if (!mine) dialog.value = { catalogId, credential }
    else if (mine.health !== 'ok') dialog.value = { catalogId, credential, replacement: mine }
    else {
      backToWaiting(true)
      toast(t('ops.toast.alreadyConnected', { name: mine.name }))
      void opsApi.test(mine.serviceId).catch(() => {})
    }
  } catch (e) {
    toastError(opsErrorText(e))
    backToWaiting(false)
  }
})

function onConnected(catalogId: string) {
  if (!catalogId) return
  toast(t('ops.add.toast.askerTold'))
  backToWaiting(true)
}
function close() {
  dialog.value = null
  backToWaiting(false)
}
function settings(serviceId: string, focus?: 'egress') {
  void router.push(pluginsLink({ plugin: serviceId, ...(focus ? { focus } : {}) }, { path: route.path, query: {} }))
}
</script>

<template>
  <main data-testid="phone-connect">
    <AddConnectionDialog
      v-if="dialog" :preset="dialog.catalogId" :preset-credential="dialog.credential" :replacement="dialog.replacement"
      @close="close" @connected="onConnected" @settings="settings"
    />
  </main>
</template>
