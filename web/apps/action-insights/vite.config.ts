import { defineConfig } from 'vite'
import { appViewConfig } from '../../vite.app.config'

// 在 web/ 目录下运行（pnpm build:apps）：产物是 apps/action-insights/dist/index.html（单个自包含文件）。
export default defineConfig(appViewConfig('apps/action-insights', 'dist'))
