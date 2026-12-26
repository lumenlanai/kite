import { createApp } from 'vue'
import { createKiteApp, type HostLink } from '../../packages/kite-app-ui/src'
import ReleaseApp from './ReleaseApp.vue'
import { createOutput } from './output'
import { liveSource } from './source'

function open(link?: HostLink) {
  const app = createKiteApp(link, { name: 'release', version: '1.0.0' })
  const source = liveSource(app)
  const output = createOutput(source)
  void app.ready.catch(() => {}).then(() => createApp(ReleaseApp, { app, source, output }).mount('#app'))
}
// 开发时离开云鸢单独打开：由示例扮演云鸢。正式产物里没有这一支，也就没有示例数据。
if (import.meta.env.DEV && window.parent === window) void import('./preview').then((x) => open(x.previewHost()))
else open()
