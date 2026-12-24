import { fileURLToPath, URL } from 'node:url'
import { execSync } from 'node:child_process'
import { existsSync, readFileSync, readdirSync } from 'node:fs'
import { mergeConfig, type Plugin } from 'vite'
import { defineConfig } from 'vitest/config'
import vue from '@vitejs/plugin-vue'

// 控制台版本号（构建期注入 __APP_VERSION__，展示在头像下拉菜单底部）。
// 取值优先级：
//   1. KITE_WEB_VERSION：发布时注入的展示版本，可附候选构建编号用于溯源。
//   2. VERSION —— CI 退化情形（直接 = tag）
//   3. git describe —— 本地/dev：取最近 tag 抽 vX.Y.Z[-rcN] 干净核心 → 4. package.json 占位
// 全程不抛错：非 git / 无 tag 环境（容器构建、测试）均能稳妥回落。
function appVersion(): string {
  const env = (process.env.KITE_WEB_VERSION || process.env.VERSION || '').trim()
  if (env) return env
  try {
    // 取最近 tag（abbrev=0：不带 -N-g<hash>-dirty 后缀），再抽出干净的 vX.Y.Z[-rcN] 核心
    // （剥掉 kite-www- 等前缀），只展示版本号本身、不带一串提交距离/哈希。
    const d = execSync('git describe --tags --abbrev=0', { encoding: 'utf8' }).trim()
    const m = d.match(/v\d+\.\d+\.\d+(?:-[\w.]+)?$/)
    if (m) return m[0]
    if (d) return d
  } catch {
    // 非 git 环境 / 无 tag → 回落 package.json
  }
  try {
    const pkg = JSON.parse(
      readFileSync(fileURLToPath(new URL('./package.json', import.meta.url)), 'utf8'),
    ) as { version?: string }
    return 'v' + (pkg.version || '0.0.0')
  } catch {
    return 'unknown'
  }
}

// 开源个人版部署参数文件里属于网页的那一段，构建期整段注入为 __KITE_PROFILE__（网页各处的默认值来源，见 src/api/profile.ts）。
// 被别的仓当依赖构建时没有这个文件：返回空对象，由那个仓自己的构建配置覆盖 define。文件在但读不通就让构建失败。
function deployWebProfile(): Record<string, unknown> {
  const file = new URL('../cmd/kite-daemon/profile_oss.json', import.meta.url)
  if (!existsSync(file)) return {}
  return (JSON.parse(readFileSync(file, 'utf8')) as { web?: Record<string, unknown> }).web ?? {}
}

// 构建出的 <html lang> 跟着部署参数的回落语言走（识别不出浏览器语言时界面用哪种语言，页面就声明哪种）。
function htmlLang(web: Record<string, unknown>) {
  const lang = web.fallbackLocale === 'en' ? 'en' : 'zh-CN'
  return {
    name: 'kite-html-lang',
    transformIndexHtml: (html: string) => html.replace(/<html lang="[^"]*"/, `<html lang="${lang}"`),
  }
}

// 「推给用户看」的开发模式（vite --mode show）：开发服务器给每个模块尾部拼的内联 sourcemap 占整页一半以上的字节，
// 这个模式下让每个模块的 map 变成空的，服务器就不再拼。只在开发服务器生效（apply: 'serve'），构建不跑；普通 `vite` 不受影响。
function showModeNoSourcemap(): Plugin {
  let on = false
  return {
    name: 'kite-show-no-sourcemap',
    apply: 'serve',
    enforce: 'post',
    configResolved(config) {
      on = config.mode === 'show'
    },
    transform(code) {
      return on ? { code, map: { mappings: '' } } : undefined
    },
  }
}

const webProfile = deployWebProfile()
const productVersion = appVersion()

// 云鸢 web 控制台构建配置。
// 开发态把 /ws、/api 代理到本地 relay（默认 8789）；可用 VITE_RELAY_TARGET 覆盖。
const base = defineConfig({
  define: {
    __APP_VERSION__: JSON.stringify(productVersion),
    // 所基于的开源核心版本：核心自己就是核心，等于产品版本；下游构建覆盖成它依赖的核心版本。
    __KITE_CORE_VERSION__: JSON.stringify(productVersion),
    // 部署没写版本时的缺省版本：核心是个人版；公网的构建片段（scripts/editions/cloud/vite.fragment.mjs）覆盖成公网版。
    __KITE_DEFAULT_EDITION__: JSON.stringify('solo'),
    __KITE_PROFILE__: JSON.stringify(webProfile),
  },
  plugins: [vue(), htmlLang(webProfile), showModeNoSourcemap()],
  build: {
    // 压缩器用 terser，**不可换回默认 esbuild**：
    // @xterm/xterm 发布的是**已压缩**的 .mjs，Vite 默认 esbuild 对其**二次压缩**会把 InputHandler.requestMode
    // （DECRQM `CSI ? Pd $ p` 模式查询处理）的变量作用域搞坏 → 运行时 `ReferenceError: i is not defined`。
    // opencode（opentui）启动必发 DECRQM 查询（`\x1b[?2026$p` 等）→ 触发该错误 → 解析器在 _innerWrite 里抛、
    // 中断后续解析 → 整屏渲染内容丢失 → 网页黑屏（claude/codex 不发 DECRQM 故不犯）。已最小 Vite repro 实证：
    // esbuild 构建复现 `i is not defined`，terser/不压缩均不复现。terser 正确压缩 xterm 已压缩代码，是此类
    // 「esbuild 二次压缩已压缩依赖」问题的标准解。
    minify: 'terser',
    // 调试日志不进生产产物：info / debug / log 的调用在压缩时整条去掉（warn / error 保留，那是给人看的故障线索）。
    terserOptions: { compress: { pure_funcs: ['console.info', 'console.debug', 'console.log'] } },
  },
  server: {
    // 生态端口登记表：kite-web dev=5341/preview=4341，strictPort 固定不漂移
    port: 5341,
    strictPort: true,
    proxy: {
      '/ws': {
        target: process.env.VITE_RELAY_TARGET || 'http://127.0.0.1:8789',
        changeOrigin: true,
        ws: true,
      },
      // 个人版的管理员登录：与页面同源、按根路径请求（登录 cookie 的作用路径是 /solo-auth）。
      '/solo-auth': {
        target: process.env.VITE_RELAY_TARGET || 'http://127.0.0.1:8789',
        changeOrigin: true,
      },
      '/api': {
        target: process.env.VITE_RELAY_TARGET || 'http://127.0.0.1:8789',
        changeOrigin: true,
        rewrite: (p) => p.replace(/^\/api/, '/v1'),
      },
    },
  },
  preview: {
    // 生态端口登记表：kite-web dev=5341/preview=4341，strictPort 固定不漂移
    port: 4341,
    strictPort: true,
  },
  test: {
    // Local agent tests share a machine with interactive sessions; never fan out by CPU count.
    maxWorkers: 1,
    environment: 'happy-dom',
    globals: true,
    include: ['src/**/*.{test,spec}.ts', 'packages/**/*.{test,spec}.ts', 'apps/**/*.{test,spec}.ts'],
    // 把测试环境钉成中文浏览器——i18n 首访会按 navigator.languages 自动识别，
    // 而 happy-dom 默认 en-US 会让全套中文断言变英文。缘由详见 setup.ts。
    setupFiles: ['src/test/setup.ts'],
  },
})

const directory = new URL('./scripts/editions/', import.meta.url)
const fragments = existsSync(directory)
  ? readdirSync(directory, { withFileTypes: true })
      .filter(entry => entry.isDirectory())
      .map(entry => new URL(entry.name + '/vite.fragment.mjs', directory))
      .filter(url => existsSync(url))
      .sort((a, b) => a.href.localeCompare(b.href))
  : []

export async function loadWebConfig() {
  let config = base
  for (const url of fragments) config = mergeConfig(config, (await import(url.href)).default)
  return config
}

export default defineConfig(loadWebConfig)
