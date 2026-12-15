<script setup lang="ts">
// 自建服务「网页登录授权」的回调页：授权方把用户带回这里（?code=&state=），完成绑定后跳回设置 · 插件里的那一项。
// 页面只说「正在完成授权…」；失败同样跳回设置，由顶部浮层说明原因，不在这页留错误。
import { onMounted } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { t, type MessageKey } from '../i18n'
import { toastError } from '../composables/useToast'
import { McpApiError, mcpApi } from '../api/mcpServicesApi'

const route = useRoute()
const router = useRouter()
const first = (v: unknown) => (Array.isArray(v) ? String(v[0] ?? '') : typeof v === 'string' ? v : '')

const FAIL_KEY: Record<string, MessageKey> = { mcp_oauth_flow_expired: 'mcp.cb.expired', mcp_oauth_flow_mismatch: 'mcp.cb.mismatch' }

onMounted(async () => {
  const code = first(route.query.code)
  const state = first(route.query.state)
  if (!code || !state || first(route.query.error)) {
    toastError(t('mcp.cb.failed'))
    await router.replace({ path: '/', query: { settings: 'plugins' } })
    return
  }
  try {
    const { serviceId } = await mcpApi.oauthComplete({ state, code })
    await router.replace({ path: '/', query: { settings: 'plugins', plugin: serviceId } })
  } catch (e) {
    toastError(t(e instanceof McpApiError ? FAIL_KEY[e.code] ?? 'mcp.cb.failed' : 'mcp.cb.failed'))
    await router.replace({ path: '/', query: { settings: 'plugins' } })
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
