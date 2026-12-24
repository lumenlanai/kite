import type { Plugin, UserConfig } from 'vite'
import vue from '@vitejs/plugin-vue'

// 应用界面的构建：每个视图产出「一个自包含的 HTML」——脚本、样式内联，图片走 data: 地址，
// 不再有任何外部引用（应用在不透明源的沙箱里跑，CSP 不放行外部来源）。
// 样式库与应用都以源码进构建，所以版本固定在应用里，宿主升级不会改变已装应用的外观。

/** 把入口 HTML 引用的脚本与样式内联进 HTML 本身，并从产物里去掉那些独立文件。 */
function inlineSingleFile(): Plugin {
  return {
    name: 'kite-app-inline-single-file',
    enforce: 'post',
    generateBundle(_options, bundle) {
      const html = Object.values(bundle).find((item) => item.type === 'asset' && item.fileName.endsWith('.html'))
      if (!html || html.type !== 'asset') return
      let source = String(html.source)
      const headBlocks: string[] = []
      const bodyBlocks: string[] = []
      for (const [name, item] of Object.entries(bundle)) {
        if (item === html) continue
        const ref = new RegExp(`\\s*<(script|link)[^>]*(?:src|href)="[^"]*${name.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')}"[^>]*>(?:</script>)?`)
        if (item.type === 'chunk' && ref.test(source)) {
          // 内联脚本里出现 </script 会提前结束标签：转义。
          bodyBlocks.push(`<script type="module">${item.code.replace(/<\/script/gi, '<\\/script')}</script>\n`)
          source = source.replace(ref, '')
          delete bundle[name]
        } else if (item.type === 'asset' && name.endsWith('.css') && ref.test(source)) {
          // 内联样式里出现 </style 同理：转义。
          headBlocks.push(`<style>${String(item.source).replace(/<\/style/gi, '<\\/style')}</style>\n`)
          source = source.replace(ref, '')
          delete bundle[name]
        }
      }
      // 先在「只剩模板」的 HTML 上定位最后一个 </head> 与 </body>（找不到就让构建报错），再一次性拼接，
      // 这样样式 / 脚本正文里即使出现这两个字样，也不会被当成插入位置。
      const headEnd = source.lastIndexOf('</head>')
      const bodyEnd = source.lastIndexOf('</body>')
      if (headEnd < 0 || bodyEnd < 0 || headEnd > bodyEnd) throw new Error('应用视图 HTML 缺少 </head> 或 </body>，无法内联')
      source = source.slice(0, headEnd) + headBlocks.join('') + source.slice(headEnd, bodyEnd) + bodyBlocks.join('') + source.slice(bodyEnd)
      html.source = source
    },
  }
}

/** 一个应用视图的构建配置：root 是视图目录（里面有 index.html），产物在 outDir/index.html。 */
export function appViewConfig(root: string, outDir: string): UserConfig {
  return {
    root,
    base: './',
    plugins: [vue(), inlineSingleFile()],
    build: {
      outDir,
      emptyOutDir: true,
      assetsInlineLimit: Number.MAX_SAFE_INTEGER,
      cssCodeSplit: false,
      modulePreload: false,
      chunkSizeWarningLimit: 2048,
      rollupOptions: { output: { inlineDynamicImports: true } },
    },
  }
}
