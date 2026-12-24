<script setup lang="ts">
// 网页登录授权的回调页：对方网站把人带回这里，带着同意（code）、拒绝或出错（error）。交给服务端后跳回设置 · 插件里的那一项。
// 页面只说「正在完成授权…」。请求成功不等于连上了，只有 outcome 是 done 才算；每种结局都由浮层说清，插件的账号没成时再落到「连接账号」，方便接着来。
// 地址里的内容先收进变量再从地址栏抹掉，不进本地存储、日志和提示。同一个参数出现两次一律不认。
import { onMounted } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { takeOwnMark } from '../components/plugins/connectWindow'
import { pluginsLink } from '../components/plugins/pluginsLink'
import { t, type MessageKey } from '../i18n'
import { toast, toastError, toastSuccess } from '../composables/useToast'
import { McpApiError, mcpApi } from '../api/mcpServicesApi'

const route = useRoute()
const router = useRouter()

const FAIL_KEY: Record<string, MessageKey> = { mcp_oauth_flow_expired: 'mcp.cb.expired', mcp_oauth_flow_mismatch: 'mcp.cb.mismatch', connect_issuer_mismatch: 'mcp.cb.mismatch', mcp_access_revoked: 'mcp.err.revoked' }
const OUTCOME_KEY: Record<string, MessageKey> = { canceled: 'mcp.cb.canceled', scope_short: 'mcp.cb.scopeShort', timeout: 'mcp.cb.expired' }

onMounted(async () => {
  const own = takeOwnMark()
  const query = route.query
  const one = (k: string) => { const v = query[k]; return typeof v === 'string' && v ? v : undefined }
  const repeated = ['state', 'code', 'error', 'iss'].some((k) => Array.isArray(query[k]))
  const [state, code, error, iss] = [one('state'), one('code'), one('error'), one('iss')]
  const issuerKey = typeof route.params.issuerKey === 'string' && route.params.issuerKey ? route.params.issuerKey : undefined
  await router.replace({ path: route.path })
  const fail = (key: MessageKey) => { toastError(t(key)); return router.replace(pluginsLink()) }
  if (repeated || !state || (!code && !error)) { await fail('mcp.cb.failed'); return }
  try {
    const r = await mcpApi.oauthComplete({ state, ...(error ? { error } : { code }), ...(iss ? { iss } : {}), ...(issuerKey ? { issuerKey } : {}) })
    const ok = r.outcome === 'done'
    // 连上了，云鸢自己打开的窗口就用完了：关掉，原来那一页会接着说「已连接」。浏览器不让关，就留在这里照常跳回设置。
    if (ok && own) { window.close(); await new Promise((r) => setTimeout(r, 300)) }
    if (ok) toastSuccess(t('mcp.cb.connected'))
    else if (r.outcome === 'exchanging') toast(t('mcp.cb.exchanging')) // 同一次授权正在另一处处理，结果由「连接账号」自己等
    else toastError(t(OUTCOME_KEY[r.outcome] ?? 'mcp.cb.failed'))
    await router.replace(pluginsLink({ plugin: r.installId || r.serviceId, ...(!ok && r.installId ? { open: 'signin' } : {}) }))
  } catch (e) {
    await fail((e instanceof McpApiError && FAIL_KEY[e.code]) || (error === 'access_denied' ? 'mcp.cb.canceled' : 'mcp.cb.failed'))
  }
})
</script>

<template>
  <main class="mcb" data-testid="mcp-oauth-callback">
    <p role="status">{{ t('mcp.cb.finishing') }}</p>
  </main>
</template>

<style scoped>
.mcb { display: flex; align-items: center; justify-content: center; min-height: 60dvh; padding: 24px; color: var(--ink-2); font-size: 14px; }
.mcb p { margin: 0; }
</style>
