// phone-links-geometry.mjs 的页面：真实应用，加一个有手机应用下载页与创作台外壳的版本；接口由门里的桩回答。只在 pnpm dev 下用。
import { startKite, type KitePlugin } from '@lumenlanai/kite-web'
import '@lumenlanai/kite-web/styles'
import { SURFACE } from '@lumenlanai/kite-web/surface'
import { h } from 'vue'

const mark = (id: string) => ({ render: () => h('div', { 'data-testid': id }) })
const plugin: KitePlugin = {
  id: 'phone-links',
  routes: [
    { name: 'devices', path: '/devices', component: mark('devices') },
    { name: 'create', path: '/create', component: mark('create'), meta: { shell: 'creator' } },
  ],
  shells: { zhaoye: mark('download'), creator: async () => mark('creator-shell') },
  surfaces: {
    [SURFACE.rootDialogs]: { component: mark('root-dialogs') },
    [SURFACE.shellAfterOpPassword]: { component: mark('after-op-password') },
  },
}
const user = { id: 'u1', nickname: 'Lin', avatarUrl: '', role: 'user', adminLevel: '' }
void startKite({
  auth: { bootstrap: async () => ({ user }), login: async () => {}, logout: async () => {}, accessToken: async () => 'tok', issuer: () => ({ baseURL: location.origin, host: location.host, clientId: 'kite' }) },
  plugins: [plugin],
})
