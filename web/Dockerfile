# kite-web 多阶段构建：node 构建静态产物 → nginx 运行时托管 + 启动时注入运行时配置。
# 构建上下文 = apps/kite-web/：docker build -f apps/kite-web/Dockerfile apps/kite-web
#
# B9 治本：accountBaseUrl 不在 build 期写死。镜像启动时由 entrypoint 用 sed 把
# index.html 占位行渲染成传入的 KITE_ACCOUNT_BASE_URL —— 同一镜像换 env 即换域（红线：禁硬编码域名）。
FROM node:22-alpine AS builder
WORKDIR /app
# 与 ci.yml / release.yml 的 pnpm 9 门保持一致；禁止 Corepack 随时间漂到新 major，
# 否则 pnpm 11 会忽略 package.json 的 overrides 并拒绝当前 lockfile 的 frozen install。
RUN corepack enable && corepack prepare pnpm@9.15.9 --activate
COPY package.json pnpm-lock.yaml ./
RUN pnpm install --frozen-lockfile
COPY . .
# prod build：mock 编译期硬关（config.ts import.meta.env.PROD 死常量短路），不带任何域名硬编码。
RUN pnpm build

FROM nginx:1.27-alpine AS runtime
# 静态产物
COPY --from=builder /app/dist /usr/share/nginx/html
# 站点 nginx（SPA history fallback + /assets 真 404）
COPY nginx.conf /etc/nginx/conf.d/default.conf
# 运行时注入 entrypoint：容器启动时把 KITE_ACCOUNT_BASE_URL 渲染进 index.html 占位行。
COPY docker-entrypoint.sh /docker-entrypoint.d/40-kite-runtime-inject.sh
RUN chmod +x /docker-entrypoint.d/40-kite-runtime-inject.sh
# nginx 官方镜像 entrypoint 会按字典序执行 /docker-entrypoint.d/*.sh 后再起 nginx，
# 我们的 40-* 脚本插在其中即可，无需覆盖 ENTRYPOINT/CMD。
EXPOSE 80
