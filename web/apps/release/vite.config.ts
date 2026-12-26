import { defineConfig } from 'vite'
import { appViewConfig } from '../../vite.app.config'

// 在 web/ 目录下运行（pnpm build:apps）：root 与 outDir 都按这个工作目录给，产物是 apps/release/dist/index.html（单个自包含文件）。
export default defineConfig(appViewConfig('apps/release', 'dist'))
