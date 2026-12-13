import { mergeConfig } from 'vite'
import { loadWebConfig } from '../vite.config.ts'

export default async function downstreamEntryConfig() {
  return mergeConfig(await loadWebConfig(), {
    plugins: [{
      name: 'kite-downstream-entry',
      transformIndexHtml: {
        order: 'pre',
        handler(html) {
          const entry = 'src="/src/main.ts"'
          if (!html.includes(entry)) throw new Error('Cannot replace the Kite web entry in index.html')
          return html.replace(entry, 'src="/e2e/downstream-entry.ts"')
        },
      },
    }],
  })
}
