<script setup lang="ts">
// 发布：产品 → 一个产品 → 某一次。同一时刻只有一层在，也只有这一层取数。
import { onBeforeUnmount } from 'vue'
import { KMain, KToast, toast, type HostTarget, type KiteApp } from '../../packages/kite-app-ui/src'
import backIcon from './icons/back.svg'
import { setLocale, t } from './i18n'
import type { Output } from './output'
import { usePlace } from './place'
import ReleaseProduct from './ReleaseProduct.vue'
import ReleaseProducts from './ReleaseProducts.vue'
import ReleaseRun from './ReleaseRun.vue'
import type { ReleaseSource } from './types'
import { iconSrc } from './view'
import './release.css'

const props = defineProps<{ app: KiteApp; source: ReleaseSource; output: Output }>()
setLocale(props.app.locale, props.app.hostContext.timeZone)
onBeforeUnmount(props.app.onHostContext((ctx) => setLocale(ctx.locale, ctx.timeZone)))
const { place, go, back } = usePlace(props.app)
const failed = () => toast(t('release.act.failed'), { tone: 'bad' })
const visit = (url: string) => void props.app.openLink(url).catch(failed)
/** 确认卡、授权和本人才能做的处理都由云鸢画，这里只请它打开。 */
const ask = (target: string, runId: string) => void props.app.hostOpen(target as HostTarget, { runId }).catch(failed)
const write = () => void props.app.hostOpen('session.new', { prefill: t('release.none.prefill'), key: 'links:release', role: 'release', covers: [] }).catch(failed)
</script>

<template>
  <div class="release-root" data-testid="release-root">
    <KMain>
      <ReleaseProducts v-if="!place.product" :source="source" @pick="go({ product: $event })" @write="write()" />
      <ReleaseProduct v-else-if="!place.run" :source="source" :product-id="place.product" :start="place.start" :version="place.version" @settled="go({ product: place.product }, true)" @write="write()" @open="(run, step) => go({ product: place.product, run, step })" @visit="visit" @card="ask('flow.card', $event)" @settle="ask('flow.settle', $event)">
        <template #back><button type="button" class="release-back" :aria-label="t('release.back')" @click="back({})"><span class="k-ico" :style="iconSrc(backIcon)" aria-hidden="true"></span></button></template>
      </ReleaseProduct>
      <ReleaseRun v-else :source="source" :output="output" :run-id="place.run" :step-id="place.step" @step="go({ ...place, step: $event }, true)" @visit="visit" @card="ask('flow.card', $event)" @settle="ask('flow.settle', $event)" @grant="ask('flow.grant', $event)">
        <template #back><button type="button" class="release-back" :aria-label="t('release.back')" @click="back({ product: place.product })"><span class="k-ico" :style="iconSrc(backIcon)" aria-hidden="true"></span></button></template>
      </ReleaseRun>
    </KMain>
    <KToast />
  </div>
</template>
