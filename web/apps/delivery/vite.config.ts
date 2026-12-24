import { defineConfig } from 'vite'
import { appViewConfig } from '../../vite.app.config'

// 在 web/ 目录下运行：产物 apps/delivery/dist/index.html。
export default defineConfig(appViewConfig('apps/delivery', 'dist'))
