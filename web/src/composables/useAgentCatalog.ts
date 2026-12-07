// 安装表（云鸢能替你装哪几家）的响应式读取：设备页「编码工具」区、设置弹框、新建会话共用。
// 同一个页面只读一次；读不到时 catalog 为 null，调用方各自说明如何退回。
import { onMounted, ref } from 'vue'
import { fetchAgentCatalog, platformInstallable, type AgentCatalogItem } from '../api/agentCatalog'

export function useAgentCatalog() {
  const catalog = ref<AgentCatalogItem[] | null>(null)
  onMounted(async () => {
    catalog.value = await fetchAgentCatalog()
  })
  // 这一家在安装表里、且这台电脑的系统能装。表还没读到（或读不到）时一律不算，不凭空给入口。
  function installableHere(vendor: string, os: string | undefined): boolean {
    return !!catalog.value?.some((it) => it.vendor === vendor && platformInstallable(it, os))
  }
  return { catalog, installableHere }
}
