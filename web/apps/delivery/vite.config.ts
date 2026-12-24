import { defineConfig, mergeConfig } from 'vite'
import { appViewConfig } from '../../vite.app.config'

// 在 web/ 目录下运行。开发时借用控制台的 public/（安装界面的原型要用那里的图标），构建产物不带它。
export default defineConfig(({ command }) => mergeConfig(appViewConfig('apps/delivery', 'dist'), { publicDir: command === 'serve' ? '../../public' : false }))
