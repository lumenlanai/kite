<script setup lang="ts">
// 应用请宿主打开的几个弹框（kite/host.open）：添加 / 换凭据 / 重新确认一家服务、加入设备、释放服务器、看会话文件、新建对话、关联对话、这个应用的权限、一家服务允许做什么、允许智能体自己开始发布、处理停下的发布、打开与新开调试页、给云电脑开机。
// 弹框是核心自己的（凭据只在这里经保管页选，应用看不到）；关上之后由 hostOpen.ts 回包，告诉应用有没有改动。
import { defineAsyncComponent, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import { pluginsLink } from '../components/plugins/pluginsLink'
import AddConnectionDialog from '../components/ops/AddConnectionDialog.vue'
import ServerReleaseDialog from '../components/ops/ServerReleaseDialog.vue'
import ConfirmDialog from '../components/ConfirmDialog.vue'
import ServerEditDialog from '../components/devices/ServerEditDialog.vue'
import ServerCredentialDialog from '../components/devices/ServerCredentialDialog.vue'
import AppPermissionDialog from '../components/plugins/AppPermissionDialog.vue'
import type { SSHServerView } from '../wire/sshServers'
import { saveActionFile } from '../api/actionFilePreview'
import { toastError } from '../composables/useToast'
import { t } from '../i18n'
import type { HostDialog } from './hostOpen'

// 用到才取：应用页本身不为它们多背代码。
const FilePreviewModal = defineAsyncComponent(() => import('../components/FilePreviewModal.vue'))
const AppStartDialog = defineAsyncComponent(() => import('./AppStartDialog.vue'))
const AppPolicyDialog = defineAsyncComponent(() => import('./AppPolicyDialog.vue'))
const AppDebugDialog = defineAsyncComponent(() => import('./AppDebugDialog.vue'))
const ContainerStartDialog = defineAsyncComponent(() => import('./ContainerStartDialog.vue'))
const FlowGrantDialog = defineAsyncComponent(() => import('../components/flows/FlowGrantDialog.vue'))
const FlowSettleDialog = defineAsyncComponent(() => import('../components/flows/FlowSettleDialog.vue'))
const AppLinkDialog = defineAsyncComponent(() => import('./AppLinkDialog.vue'))

const props = defineProps<{ dialog: HostDialog | null }>()
const router = useRouter()
const changed = ref(false)
const joinEditing = ref<SSHServerView>()
const joinCredentials = ref<SSHServerView>()
const joinOpen = ref(false)
watch(() => props.dialog, (d) => { changed.value = false; joinOpen.value = d?.kind === 'join'; joinEditing.value = undefined; joinCredentials.value = undefined })

function finish() { props.dialog?.done(changed.value) }
function joined(server: SSHServerView) {
  changed.value = true
  joinEditing.value = undefined
  if (!server.credential) joinCredentials.value = server
  else finish()
}
async function download() {
  if (props.dialog?.kind === 'file' && !(await saveActionFile(props.dialog.file))) toastError(t('apps.file.saveFailed'))
}
function settings(serviceId: string, focus?: 'egress') {
  void router.push(pluginsLink({ plugin: serviceId, ...(focus ? { focus } : {}) }, { path: router.currentRoute.value.path, query: { ...router.currentRoute.value.query } }))
}
</script>

<template>
  <AddConnectionDialog
    v-if="dialog?.kind === 'connect'" :preset="dialog.catalogId" :preset-credential="dialog.credential" :replacement="dialog.replacement"
    @close="finish" @connected="changed = true" @refresh="changed = true" @settings="settings"
  />
  <ServerReleaseDialog v-else-if="dialog?.kind === 'release'" :server-id="dialog.serverId" :name="dialog.name" @close="finish" @released="changed = true" />
  <AppPermissionDialog v-else-if="dialog?.kind === 'permissions'" :install-id="dialog.installId" @close="finish" @changed="changed = true" />
  <AppPolicyDialog v-else-if="dialog?.kind === 'policy'" :install-id="dialog.installId" @close="finish" @changed="changed = true" />
  <FlowGrantDialog v-else-if="dialog?.kind === 'grant'" :run-id="dialog.runId" @close="finish" @changed="changed = true" />
  <FlowSettleDialog v-else-if="dialog?.kind === 'settle'" :run="dialog.run" @close="finish" @changed="changed = true" />
  <template v-else-if="dialog?.kind === 'join' && joinOpen">
    <ServerEditDialog v-if="!joinCredentials" :server="joinEditing" :prefill="{ name: dialog.name, host: dialog.address }" @saved="joined" @close="finish" />
    <ServerCredentialDialog v-else :server="joinCredentials" @close="finish" @saved="finish" @edit="joinEditing = joinCredentials; joinCredentials = undefined" />
  </template>
  <Teleport v-else-if="dialog?.kind === 'file'" to="body">
    <FilePreviewModal :name="dialog.file.path.split('/').pop() ?? ''" :action-file="dialog.file" :download="download" @close="finish">
      <template #actions><button type="button" class="fp-btn" data-testid="app-file-download" @click="download">{{ t('storage.menu.download') }}</button></template>
    </FilePreviewModal>
  </Teleport>
  <AppStartDialog v-else-if="dialog?.kind === 'start'" :app="dialog.app" :prefill="dialog.prefill" @started="dialog.started" @close="finish" />
  <AppStartDialog v-else-if="dialog?.kind === 'compose'" :machine-id="dialog.machineId" @started="dialog.started" @close="finish" />
  <ConfirmDialog
    v-else-if="dialog?.kind === 'page'" open :title="t('apps.page.confirm', { title: dialog.title })" :confirm-label="t('apps.link.go')"
    data-testid="app-page-confirm" @confirm="dialog.go()" @cancel="finish"
  />
  <AppDebugDialog v-else-if="dialog?.kind === 'debug'" :machine-id="dialog.machineId" :port="dialog.port" @opened="changed = true" @close="finish" />
  <ContainerStartDialog v-else-if="dialog?.kind === 'power'" :key="dialog.containerId" :container-id="dialog.containerId" :name="dialog.name" @started="changed = true" @close="finish" />
  <AppLinkDialog
    v-else-if="dialog?.kind === 'link'" :install-id="dialog.installId" :link-key="dialog.key" :options="dialog.options" :cover="dialog.cover"
    @saved="changed = true; finish()" @close="finish"
  />
</template>
