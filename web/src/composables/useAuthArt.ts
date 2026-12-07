// 登录类整页（团队版登录 / 激活、个人版初始化 / 登录）的长空背景图：先预载，载入成功才给 <html> 挂 img-auth；
// 载不出来就不挂，样式回到 styles/authSurface.css 里的渐变，页面照常可用。团队版与个人版共用这一份。
import { onBeforeUnmount, onMounted, watch } from 'vue'
import { useThemeStore } from '../stores/theme'

const AUTH = {
  light: new URL('../assets/auth/login-bg-light.webp', import.meta.url).href,
  dark: new URL('../assets/auth/login-bg-dark.webp', import.meta.url).href,
}

export function preload(src: string): Promise<boolean> {
  return new Promise((resolve) => {
    const im = new Image()
    im.onload = () => resolve(true)
    im.onerror = () => resolve(false)
    im.src = src
  })
}

export function useAuthArt() {
  const theme = useThemeStore()
  const root = () => document.documentElement
  let gone = false
  async function apply() {
    const src = AUTH[theme.isDark ? 'dark' : 'light']
    const ok = await preload(src)
    if (gone) return
    if (ok) root().style.setProperty('--auth-img', `url("${src}")`)
    root().classList.toggle('img-auth', ok)
  }
  const stop = watch(() => theme.isDark, () => void apply())
  onMounted(() => void apply())
  onBeforeUnmount(() => {
    gone = true
    stop()
    root().classList.remove('img-auth')
    root().style.removeProperty('--auth-img')
  })
}
