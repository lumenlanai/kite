# web

Kite 的网页控制台，Vue 3 + Vite + TypeScript。

## 开发

    pnpm install
    pnpm dev          # 默认使用内置演示数据，不连 relay 也能看全部页面

- 连本机 relay：打开 `?mock=0`，或设置 `VITE_KITE_MOCK=0`。WebSocket 经 vite 代理到 `127.0.0.1:8789`，可用 `VITE_RELAY_TARGET` 改。

## 检查

    pnpm type-check
    pnpm build
    pnpm test:unit

## 结构

- `src/wire/`：与 Go `wire` 包逐字段对应的消息类型。
- `src/api/`：与 relay 的连接、命令与演示数据。
- `src/stores/`：pinia 状态。
- `src/views/`、`src/components/`：页面与组件。
- `src/editions/solo/`：单人自托管版特有的页面（初始化、登录、修改口令）。
- `src/i18n/`：中英文文案；界面上的文字一律从这里取。

# web (English)

The Kite web console: Vue 3 + Vite + TypeScript.

## Develop

    pnpm install
    pnpm dev          # uses built-in demo data; every page works without a relay

- To use a local relay, open `?mock=0` or set `VITE_KITE_MOCK=0`. The WebSocket is proxied by vite to `127.0.0.1:8789`; override with `VITE_RELAY_TARGET`.

## Check

    pnpm type-check
    pnpm build
    pnpm test:unit

## Layout

- `src/wire/`: message types that match the Go `wire` package field by field.
- `src/api/`: relay connection, commands and demo data.
- `src/stores/`: pinia stores.
- `src/views/`, `src/components/`: pages and components.
- `src/editions/solo/`: pages specific to the single-user self-hosted edition (setup, login, password change).
- `src/i18n/`: Chinese and English strings; all UI text comes from here.
