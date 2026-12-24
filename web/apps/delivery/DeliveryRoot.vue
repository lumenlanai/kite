<script setup lang="ts">
// 把界面接到云鸢：语言跟着云鸢走，停在哪里写进云鸢的地址。
import { onBeforeUnmount } from 'vue'
import type { KiteApp } from '../../packages/kite-app-ui/src'
import DeliveryApp from './DeliveryApp.vue'
import { setLocale, t } from './i18n'
import { usePlace } from './place'
import type { DeliveryChoices, DeliveryProduct, SaveDelivery } from './types'

const props = defineProps<{ app: KiteApp }>()
setLocale(props.app.locale)
onBeforeUnmount(props.app.onHostContext((ctx) => setLocale(ctx.locale)))
const { place, go, swap, back } = usePlace(props.app)

const products: DeliveryProduct[] = []
const choices: DeliveryChoices = { milestone: [], acceptance: [], repo: [] }
const save: SaveDelivery = async () => t('delivery.err.save')
</script>

<template>
  <DeliveryApp :products="products" :choices="choices" :place="place" :save="save" @go="go" @swap="swap" @back="back" />
</template>
