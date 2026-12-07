<script setup lang="ts">
// 对话命令 /mcp 的结果弹框：这个对话经云鸢接入的 MCP 服务及状态（只读，来自会话所在电脑此刻读到的情况）。
// 宽屏居中，窄屏全屏；列表区自己滚动，标题与按钮固定。副标题、「没有叫某某的服务」说明共用副标题那一行（替换文字，不加行）。
import { computed, onBeforeUnmount, onMounted } from 'vue'
import DialogMotion from '../DialogMotion.vue'
import { locale } from '../../i18n'
import { chatMessages } from '../../i18n/chat'
import type { SessionMCPListing, SessionMCPListingServer } from '../../wire/events'

const props = defineProps<{ open: boolean; listing: SessionMCPListing | null }>()
const emit = defineEmits<{ close: []; closed: []; go: [] }>()

const words = computed(() => chatMessages[locale.value])
const servers = computed(() => props.listing?.servers ?? [])
// 带了服务名但没有同名服务：副标题改写成说明（下面列的是全部服务）。
const noMatch = computed(() => !!props.listing?.filter && !servers.value.some((s) => s.name === props.listing?.filter))
const subtitle = computed(() => (noMatch.value ? words.value.mcpNoMatch.replace('{args}', () => props.listing?.filter ?? '') : words.value.mcpSubtitle))

const sourceText = (s: SessionMCPListingServer) => (s.source === 'app' ? words.value.mcpSourceApp : words.value.mcpSourceKite)
function stateOf(s: SessionMCPListingServer): { text: string; tone: 'on' | 'start' | 'off' } {
  const w = words.value
  if (s.state === 'connected') return { text: w.mcpConnected, tone: 'on' }
  if (s.state === 'connected_at_start') return { text: w.mcpConnectedAtStart, tone: 'start' }
  if (s.reason === 'bridge_closed') return { text: w.mcpBridgeClosed, tone: 'off' }
  if (s.reason === 'not_ready') return { text: w.mcpConnecting, tone: 'off' }
  if (s.reason === 'app_unavailable') return { text: w.mcpAppUnavailable, tone: 'off' }
  return { text: w.mcpNotConnected, tone: 'off' }
}

function onKey(e: KeyboardEvent) {
  if (e.key === 'Escape' && props.open && !e.defaultPrevented) emit('close')
}
onMounted(() => window.addEventListener('keydown', onKey))
onBeforeUnmount(() => window.removeEventListener('keydown', onKey))
</script>

<template>
  <Teleport to="body">
    <DialogMotion :open="open" class="scd-host" data-testid="session-command-dialog" @click.self="emit('close')" @closed="emit('closed')">
      <section class="scd" role="dialog" aria-modal="true" :aria-label="words.mcpTitle">
        <header class="scd-head">
          <h2 class="scd-title" data-testid="session-command-title">{{ words.mcpTitle }}</h2>
          <p class="scd-sub" data-testid="session-command-sub">{{ subtitle }}</p>
        </header>
        <div class="scd-body">
          <p v-if="!servers.length" class="scd-empty" data-testid="session-command-empty">{{ words.mcpEmpty }}</p>
          <table v-else class="scd-table" data-testid="session-command-table">
            <thead>
              <tr>
                <th scope="col">{{ words.mcpColServer }}</th>
                <th scope="col">{{ words.mcpColSource }}</th>
                <th scope="col">{{ words.mcpColStatus }}</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="s in servers" :key="`${s.source}:${s.name}`" data-testid="session-command-row">
                <td class="scd-name">{{ s.name }}</td>
                <td>{{ sourceText(s) }}</td>
                <td class="scd-state" :data-tone="stateOf(s).tone"><i class="scd-dot" aria-hidden="true"></i>{{ stateOf(s).text }}</td>
              </tr>
            </tbody>
          </table>
        </div>
        <footer class="scd-foot">
          <button type="button" class="scd-btn" data-testid="session-command-go" @click="emit('go')">{{ words.mcpGo }}</button>
          <button type="button" class="scd-btn primary" data-testid="session-command-close" @click="emit('close')">{{ words.mcpClose }}</button>
        </footer>
      </section>
    </DialogMotion>
  </Teleport>
</template>

<style scoped>
.scd-host { --kd-z: var(--z-confirm); padding: 20px; }
.scd { display: flex; flex-direction: column; box-sizing: border-box; width: min(680px, calc(100vw - 40px)); max-height: min(80dvh, calc(100dvh - 40px)); color: var(--ink); background: var(--paper-2); border: 1px solid var(--line); border-radius: 14px; box-shadow: 0 24px 60px -16px rgba(var(--shadow-rgb), .4); overflow: hidden; outline: 0; }
.scd-head { flex: none; display: flex; flex-direction: column; gap: 4px; padding: 18px 22px 8px; min-width: 0; }
.scd-title { margin: 0; font-size: 16px; font-weight: 600; overflow-wrap: anywhere; }
.scd-sub { margin: 0; font-size: 12.5px; line-height: 1.5; color: var(--ink-2); overflow-wrap: anywhere; }
.scd-body { flex: 1 1 auto; min-height: 0; padding: 4px 22px 12px; overflow-y: auto; overscroll-behavior: contain; }
.scd-empty { margin: 18px 0; font-size: 13.5px; color: var(--ink-2); }
.scd-table { width: 100%; border-collapse: collapse; font-size: 13px; }
.scd-table th { padding: 6px 8px 6px 0; text-align: left; font-weight: 500; font-size: 12px; color: var(--ink-2); border-bottom: 1px solid var(--line); }
.scd-table td { padding: 9px 8px 9px 0; vertical-align: top; border-bottom: 1px solid var(--line); overflow-wrap: anywhere; }
.scd-name { font-family: var(--mono); font-size: 12.5px; }
.scd-state { color: var(--ink-2); }
.scd-dot { display: inline-block; width: 8px; height: 8px; margin-right: 7px; border-radius: 50%; vertical-align: 0; background: var(--ink-faint); }
.scd-state[data-tone='on'] .scd-dot { background: var(--teal); }
.scd-state[data-tone='start'] .scd-dot { background: transparent; box-shadow: inset 0 0 0 1.5px var(--teal); }
.scd-foot { flex: none; display: flex; justify-content: flex-end; gap: 8px; padding: 10px 22px 18px; }
.scd-btn { padding: 6px 16px; font: inherit; font-size: 13px; color: var(--ink-2); background: transparent; border: 1px solid var(--line); border-radius: 8px; cursor: pointer; }
.scd-btn.primary { color: var(--paper-2); background: var(--ink); border-color: var(--ink); }
.scd-btn:focus-visible { outline: 2px solid var(--azure); outline-offset: 2px; }
@media (max-width: 640px) {
  .scd-host { align-items: stretch; padding: 0; }
  .scd { width: 100vw; height: 100dvh; max-height: 100dvh; border: 0; border-radius: 0; }
  .scd-head { padding: 16px 16px 6px; }
  .scd-body { padding: 4px 16px 10px; }
  .scd-foot { padding: 10px 16px calc(14px + env(safe-area-inset-bottom, 0px)); }
}
</style>
