<script setup lang="ts">
// 调试地址失效说明页。
//
// 隧道子域上的门是服务端的，但**文案在这里出**——服务端只回码，它没有账号语言这个概念。
// 用户从那个地址被送到这里时，页面要回答的只有两件事：为什么打不开、下一步做什么。
import { computed } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { t } from '../i18n'

const route = useRoute()
const router = useRouter()

const message = computed(() => {
  const reason = String(route.query.reason || '')
  // 「没有凭据」与「已经不在了」对用户是两件事：前者是「你得从云鸢里打开」，
  // 后者是「它到期或被关了，再开一个」。糊成一句会让人反复试同一个链接。
  if (reason === 'unauthorized' || reason === 'bad_ticket') return t('debug.unavailable.unauthorized')
  return t('debug.unavailable.gone')
})
</script>

<template>
  <main class="du">
    <div class="du-card" data-testid="debug-unavailable">
      <h1>{{ t('debug.unavailable.title') }}</h1>
      <p>{{ message }}</p>
      <button type="button" class="du-btn" @click="router.push('/')">
        {{ t('debug.unavailable.back') }}
      </button>
    </div>
  </main>
</template>

<style scoped>
.du {
  min-height: 100dvh;
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 24px;
  background: var(--bg, #f8fafc);
}
.du-card {
  width: min(420px, 100%);
  background: var(--surface, #fff);
  border-radius: 14px;
  padding: 24px;
  box-shadow: 0 12px 36px rgba(15, 23, 42, 0.12);
  text-align: center;
}
.du-card h1 {
  margin: 0 0 10px;
  font-size: 17px;
  color: var(--text, #111827);
}
.du-card p {
  margin: 0 0 18px;
  font-size: 13px;
  line-height: 1.6;
  color: var(--muted, #6b7280);
}
.du-btn {
  min-height: 36px;
  padding: 0 18px;
  border-radius: 8px;
  border: 1px solid var(--accent, #1f2937);
  background: var(--accent, #1f2937);
  color: #fff;
  font-size: 13px;
  cursor: pointer;
}
</style>
