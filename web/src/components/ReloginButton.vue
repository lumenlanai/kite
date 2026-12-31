<script setup lang="ts">
// 受限登录里办不了的事，原按钮的位置换成这一个：先退出，再走普通登录，回到当前这一页（给了卡号就回到那张卡）。
// 外观由调用方给 class；原按钮说的是哪件事从周围看不出来时，由调用方给 label。
import { ref } from 'vue'
import { useRoute } from 'vue-router'
import { toastError } from '../composables/useToast'
import { t } from '../i18n'
import { useAuthStore } from '../stores/auth'
import { useRouteDialogsStore } from '../stores/routeDialogs'
import { returnAddress } from '../util/mobileHandoff'

const props = defineProps<{ card?: string; label?: string }>()
const auth = useAuthStore()
const dialogs = useRouteDialogsStore()
const route = useRoute()
const busy = ref(false)

function backTo(): string {
  const url = new URL(returnAddress(route), location.origin)
  // 「等你决定」开着时（例如从卡上弹出的操作密码层）没有给卡号，就回到打开它时定位的那张。
  const inDeck = dialogs.active === 'waiting'
  const card = props.card ?? (inDeck ? dialogs.focus.decision : undefined)
  if (card || inDeck) url.searchParams.set('dialog', 'waiting')
  if (card) url.searchParams.set('dialogFocus', `decision:${card}`)
  return url.pathname + url.search + url.hash
}

async function relogin() {
  if (busy.value) return
  busy.value = true
  try {
    await auth.relogin(backTo())
    // 正常会整页跳走，按钮保持不可点。
  } catch {
    toastError(t('auth.relogin.failed'))
    busy.value = false
  }
}
</script>

<template>
  <button type="button" class="relogin" :disabled="busy" data-testid="relogin" @click="relogin">{{ label ?? t('auth.relogin') }}</button>
</template>
