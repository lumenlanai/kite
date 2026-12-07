#!/bin/sh
# kite-web 运行时配置注入（B9 治本）。
#
# 在容器启动时（被 nginx 官方镜像的 /docker-entrypoint.d 机制调用，nginx 起之前），
# 把环境变量 KITE_ACCOUNT_BASE_URL 渲染进 index.html 的占位行：
#
#   <script>
#     window.__KITE_RUNTIME__ = window.__KITE_RUNTIME__ || {};
#     /* __KITE_RUNTIME_PLACEHOLDER__ */     <-- 本脚本把这行替换成赋值语句
#   </script>
#
# 替换后：window.__KITE_RUNTIME__.accountBaseUrl = "<KITE_ACCOUNT_BASE_URL>";
# 这样 sdk.ts detectBaseURL() 在运行时读到注入值，一份产物换域复用——禁把域名 build 期写死（红线）。
#
# 幂等：每次都从「占位标记行」重写，故重启 / 多次执行结果一致（占位标记保留在替换出的注释里）。
# 本地干跑（不进容器）：
#   KITE_ACCOUNT_BASE_URL=https://account.example.com \
#     INDEX_HTML=path/to/index.html sh apps/kite-web/docker-entrypoint.sh
set -eu

# index.html 路径：容器内默认 nginx 根；可用 INDEX_HTML 覆盖（本地干跑用）。
INDEX_HTML="${INDEX_HTML:-/usr/share/nginx/html/index.html}"

if [ ! -f "$INDEX_HTML" ]; then
  echo "[kite-runtime-inject] index.html 不存在：$INDEX_HTML，跳过注入" >&2
  exit 0
fi

ACCOUNT_BASE_URL="${KITE_ACCOUNT_BASE_URL:-}"

if [ -z "$ACCOUNT_BASE_URL" ]; then
  # 未传 env：不注入，保留占位 → sdk 回落 VITE_ACCOUNT_BASE_URL / DEFAULT_BASE。
  echo "[kite-runtime-inject] 未设 KITE_ACCOUNT_BASE_URL，保留占位（sdk 将回落构建期 env / 默认域）" >&2
  exit 0
fi

# 防注入：account 域只允许 https?:// 开头、不含引号 / 尖括号 / 反斜杠（防 </script> 逃逸与 XSS）。
case "$ACCOUNT_BASE_URL" in
  http://*|https://*) ;;
  *)
    echo "[kite-runtime-inject] KITE_ACCOUNT_BASE_URL 必须以 http(s):// 开头：$ACCOUNT_BASE_URL" >&2
    exit 1
    ;;
esac
case "$ACCOUNT_BASE_URL" in
  *'"'*|*'<'*|*'>'*|*'\'*|*'/*'*|*'*/'*)
    echo "[kite-runtime-inject] KITE_ACCOUNT_BASE_URL 含非法字符（引号 / 尖括号 / 反斜杠 / 注释符）：$ACCOUNT_BASE_URL" >&2
    exit 1
    ;;
esac

# 幂等替换：把「（可选的上次注入赋值）+ 占位标记注释」整体重写为「本次赋值 + 占位标记」。
# 匹配 `.*/* __KITE_RUNTIME_PLACEHOLDER__ */`——含标记行从行首到标记的全部内容，
# 这样无论是首注入（裸标记）还是重注入（前面已有赋值）都被整体替换，不会累积旧赋值。
# 注意：sed 分隔符用 '|'，故 URL 不能含 '|'（http(s) URL 正常不含；上面已禁尖括号引号反斜杠）。
INJECT="    window.__KITE_RUNTIME__.accountBaseUrl = \"${ACCOUNT_BASE_URL}\"; /* __KITE_RUNTIME_PLACEHOLDER__ */"
TMP="$(mktemp)"
sed "s|^.*/\* __KITE_RUNTIME_PLACEHOLDER__ \*/.*\$|${INJECT}|" "$INDEX_HTML" > "$TMP"

if ! grep -q "accountBaseUrl = \"${ACCOUNT_BASE_URL}\"" "$TMP"; then
  echo "[kite-runtime-inject] 注入失败：index.html 未找到占位标记 __KITE_RUNTIME_PLACEHOLDER__" >&2
  rm -f "$TMP"
  exit 1
fi

cat "$TMP" > "$INDEX_HTML"
rm -f "$TMP"
echo "[kite-runtime-inject] 已注入 window.__KITE_RUNTIME__.accountBaseUrl = ${ACCOUNT_BASE_URL}"
