import { defineConfig, mergeConfig } from 'vite'
import { appViewConfig } from '../../vite.app.config'

// 在 web/ 目录下运行。开发时借用控制台的 public/（安装界面的原型要用那里的图标），构建产物不带它。
// 开发时图标不内联：公共组件的下拉箭头与关闭图标内联后显示不出来。
export default defineConfig(({ command }) => mergeConfig(appViewConfig('apps/delivery', 'dist'), command === 'serve' ? { publicDir: '../../public', build: { assetsInlineLimit: 0 } } : { publicDir: false }))
