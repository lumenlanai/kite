<script setup lang="ts">
// 桌面控制台外壳：顶栏、各类横幅、页面出口，以及只在控制台出现的全局弹层与首登选择。
// 全站共用的弹层（充值、设置、协议同意、等你决定）由 App.vue 单挂，这里不重复。
import { useRoute } from 'vue-router'
import Topbar from '../components/Topbar.vue'
import OnboardingHost from '../components/OnboardingHost.vue'
import WebUpdateBanner from '../components/WebUpdateBanner.vue'
import HandoffDialog from '../components/agentloop/HandoffDialog.vue'
import OpPasswordDialog from '../components/OpPasswordDialog.vue'
import UiModeGate from '../components/uimode/UiModeGate.vue'
import SiteFooter from '../components/SiteFooter.vue'
import { useUiModeGate } from '../composables/useUiModeGate'
import { SURFACE, surfaceComponent, surfaceVisible } from '@lumenlanai/kite-web/surface'

const route = useRoute()
// 站点页脚与首登的两道选择可由插件收起（内网团队版：没有创作模式选择与站点页脚）。
const footerVisible = surfaceVisible(SURFACE.siteFooter)
const firstRunGates = surfaceVisible(SURFACE.firstRunGates)
// 第一道「默认模式（创作 / 开发）」由版本给（有创作台的版本才有）。
const FocusGate = surfaceComponent(SURFACE.firstRunGates)
const { gateVisible: uiModeGateVisible, focusGateVisible } = useUiModeGate(() => route.name)
// 版本自己的提示带与弹框从插槽来（公网：订阅横幅 + 存储超额、订阅成功、升级提示；团队版：授权提示带），各占原来的位置。
const shellBanner = surfaceComponent(SURFACE.shellBanner)
const afterOnboarding = surfaceComponent(SURFACE.shellAfterOnboarding)
const afterOpPassword = surfaceComponent(SURFACE.shellAfterOpPassword)
</script>

<template>
  <Topbar />
  <WebUpdateBanner />
  <component :is="shellBanner" v-if="shellBanner" />
  <router-view />
  <OnboardingHost :narrow="false" />
  <component :is="afterOnboarding" v-if="afterOnboarding" />
  <OpPasswordDialog />
  <component :is="afterOpPassword" v-if="afterOpPassword" />
  <HandoffDialog />
  <SiteFooter v-if="footerVisible" />
  <!-- 首次登录：同意协议之后先选默认模式（创作 / 开发），再选使用方式；选了创作直接进创作台、不再追问使用方式。 -->
  <component :is="FocusGate" v-if="firstRunGates && FocusGate && focusGateVisible" />
  <UiModeGate v-else-if="firstRunGates && uiModeGateVisible" />
</template>
