import { createApp } from 'vue'
import { createKiteApp } from '../../packages/kite-app-ui/src'
import ReleaseApp from './ReleaseApp.vue'
import { createOutput } from './output'
import { previewHost } from './preview'
import { sampleSource } from './sample'

// 离开云鸢单独打开时，地址、语言和主题取自网址，方便逐个状态查看。
const app = createKiteApp(window.parent === window ? previewHost() : undefined, { name: 'release', version: '1.0.0' })
const source = sampleSource({ empty: new URLSearchParams(location.search).has('empty') })
const output = createOutput(source)
void app.ready.catch(() => {}).then(() => createApp(ReleaseApp, { app, source, output }).mount('#app'))
