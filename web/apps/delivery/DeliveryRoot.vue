<script setup lang="ts">
// 把界面接到云鸢：语言和时区跟着云鸢走，停在哪里写进云鸢的地址，内容由 data.ts 给。
import { onBeforeUnmount } from 'vue'
import type { KiteApp } from '../../packages/kite-app-ui/src'
import DeliveryApp from './DeliveryApp.vue'
import { useDelivery } from './data'
import { setLocale } from './i18n'
import { usePlace } from './place'
import { setZone } from './texts'

const props = defineProps<{ app: KiteApp }>()
setLocale(props.app.locale)
setZone(props.app.hostContext.timeZone)
onBeforeUnmount(props.app.onHostContext((ctx) => { setLocale(ctx.locale); setZone(ctx.timeZone) }))
const { place, go, swap, back } = usePlace(props.app)
const { products, choices, state, busy, refresh, open, pick, act, save } = useDelivery(props.app, place, go)
</script>

<template>
  <DeliveryApp :products="products" :choices="choices" :state="state" :busy="busy" :place="place" :save="save" @go="go" @swap="swap" @back="back" @act="act" @open="open" @refresh="refresh" @pick="pick" />
</template>
