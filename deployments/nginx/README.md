# 用 nginx 部署网页入口

The release also includes `kite-server-linux-amd64.tar.gz`. See the [test environment runbook](../testenv/README.md) for setup.

网页、relay API 与 WebSocket 共用一个 HTTPS 域名，由 nginx 提供。

1. 在 `web/` 下运行 `pnpm build`，把 `web/dist/` 的内容放到 `/usr/share/nginx/html/`。`index.html` 用构建产物原样，不要改，nginx 会在里面写入运行时配置。
2. 把站点证书和私钥分别放到 `/etc/nginx/certs/web.pem`、`/etc/nginx/certs/web.key`，把同目录的 `nginx.conf` 装为站点配置（放在 `http` 块下，需要 `http_sub_module`）。
3. 在同一台机器上运行 `kite-relay`，设置 `KITE_RELAY_ADDR=127.0.0.1:8789`，只在本机监听（默认是 `0.0.0.0:8789`）。用 `KITE_RELAY_DB_DSN` 指向 MySQL（版本见 `deployments/mysql-version`）。`KITE_RELAY_WEB_ORIGINS`、`KITE_RELAY_WEB_APP_BASE_URL`、`KITE_RELAY_INSTALL_BASE_URL` 都填站点的 HTTPS 地址；`KITE_RELAY_TRUSTED_PROXIES=127.0.0.1` 让 relay 按 nginx 转来的真实来源计算登录失败次数。新装站点同时设置 `KITE_RELAY_OP_PASSWORD_REQUIRED=true`，让高危操作要求操作密码；此前部署的站点保持原设置即可。
   再把 [`internal/relay/.env.example`](../../internal/relay/.env.example) 里的 `KITE_ADDON_INDEX_URL` 一行抄进来，插件页才有可添加的插件：relay 启动时、之后每 6 小时以及检查更新时经 HTTPS 读取目录与它的签名文件，安装或更新插件时按目录里写的地址下载插件包；这些只是下载请求，不发送账号或对话内容。可以改成别的目录，留空就是关闭。升级前就部署好的站点要自己加上这一行并重启 relay。
4. `nginx -t` 检查通过后加载配置。第一次打开站点时，在设置页填写 relay 启动日志里的设置码，设置管理员口令；以后从 `/login` 登录，在头像菜单里修改口令。
5. 忘记口令时，在 relay 所在机器上运行 `kite-relay admin-reset`，按提示输入两次新口令；运行时要带上 relay 的数据库配置（`KITE_RELAY_DB_DSN`）。

nginx 做的转发：`/solo-auth/` 原样转给 relay，使用站点的 Secure 会话 Cookie 与 `X-CSRF-Token`；`/api/` 转到 relay 的 `/v1/`；网页 WebSocket 走 `/ws/v1/web/connect`；`/install` 与 `/install.ps1` 是给电脑安装 daemon 的脚本。

默认使用 [Kite GitHub Release 工作流](../../.github/workflows/release.yml) 发布的电脑端程序：在 relay 中设置 `KITE_RELAY_DAEMON_RELEASE_BASE=https://github.com/lumenlanai/kite/releases`，`KITE_RELAY_DAEMON_VERSION` 填要使用的标签。再设 `KITE_RELAY_DAEMON_AUTOUPDATE=1`，已接入的电脑会自动更新到这个标签；以后改标签并重启 relay 即可让电脑更新。自己编译的电脑端程序不会自动更新。仓库不能匿名下载时，按 [部署指引](../agent-setup.md) 第 4.1 节自建下载点（连同 `manifest.json` 与 `manifest.json.sig` 一起放）。

## 远程查看页面（可选）

开通后，智能体请你看的调试页可以在网页的「调试页」应用里直接打开；没开通时打不开这些页面，也不会自动装上这个应用。

1. 准备一个专用的域名，例如 `debug.example.com`，把 `*.debug.example.com` 解析到这台机器，并申请覆盖 `*.debug.example.com` 的通配证书。
2. 在 nginx 里为它加一个站点，把所有请求转给 relay。这一段放在 `nginx.conf` 的站点旁边，沿用其中的 `kite_solo_relay` 与 `$kite_solo_connection`：

```nginx
server {
    listen 443 ssl;
    server_name *.debug.example.com;
    ssl_certificate     /etc/nginx/certs/debug.pem;
    ssl_certificate_key /etc/nginx/certs/debug.key;
    ssl_protocols TLSv1.2 TLSv1.3;

    location / {
        proxy_pass http://kite_solo_relay;
        proxy_http_version 1.1;
        proxy_set_header Host $http_host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $remote_addr;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection $kite_solo_connection;
        proxy_buffering off;
        proxy_read_timeout 1h;
        client_max_body_size 64m;
    }
}
```

3. 在 relay 中设置 `KITE_RELAY_TUNNEL_DOMAIN=debug.example.com`（不带 `*.`），重启 relay，并重新加载 nginx。

# Deploying the web entry with nginx (English)

One HTTPS domain serves the web app, the relay API and the WebSocket, behind nginx.

1. In `web/`, run `pnpm build` and copy the contents of `web/dist/` to `/usr/share/nginx/html/`. Keep `index.html` as built; nginx writes the runtime settings into it.
2. Put the site certificate and key at `/etc/nginx/certs/web.pem` and `/etc/nginx/certs/web.key`, and install `nginx.conf` from this directory as the site config (inside the `http` block; requires `http_sub_module`).
3. Run `kite-relay` on the same machine with `KITE_RELAY_ADDR=127.0.0.1:8789` so it listens only locally (the default is `0.0.0.0:8789`). Point `KITE_RELAY_DB_DSN` at MySQL (version in `deployments/mysql-version`). Set `KITE_RELAY_WEB_ORIGINS`, `KITE_RELAY_WEB_APP_BASE_URL` and `KITE_RELAY_INSTALL_BASE_URL` to the site's HTTPS address; `KITE_RELAY_TRUSTED_PROXIES=127.0.0.1` lets the relay count failed logins by the real client address nginx passes on. New installations should also set `KITE_RELAY_OP_PASSWORD_REQUIRED=true` so high-risk actions require the operation password; existing installations keep their current setting.
   Also copy the `KITE_ADDON_INDEX_URL` line from [`internal/relay/.env.example`](../../internal/relay/.env.example) so the Plugins page has plugins to add: the relay reads the directory and its signature over HTTPS at startup, every 6 hours and when you check for updates, and downloads a plugin package from the address the directory gives when you install or update one. These are plain download requests; no account data or conversations are sent. Point it at another directory, or leave it empty to turn it off. A site deployed before this setting existed has to add the line itself and restart the relay.
4. Check with `nginx -t`, then reload. On first visit, enter the setup code from the relay's startup log on the setup page and choose the administrator password. After that, sign in at `/login`; change the password from the avatar menu.
5. If you forget the password, run `kite-relay admin-reset` on the relay machine and enter the new password twice when prompted. Run it with the relay's database settings (`KITE_RELAY_DB_DSN`).

What nginx forwards: `/solo-auth/` goes to the relay unchanged, using the site's Secure session cookie and `X-CSRF-Token`; `/api/` maps to the relay's `/v1/`; the web WebSocket is `/ws/v1/web/connect`; `/install` and `/install.ps1` are the daemon install scripts.

Use the desktop programs published by the [Kite GitHub Release workflow](../../.github/workflows/release.yml) by default: set `KITE_RELAY_DAEMON_RELEASE_BASE=https://github.com/lumenlanai/kite/releases` on the relay and set `KITE_RELAY_DAEMON_VERSION` to the tag to use. Also set `KITE_RELAY_DAEMON_AUTOUPDATE=1` and connected computers update themselves to that tag; to update them later, change the tag and restart the relay. Programs you build yourself do not update themselves. If the repository cannot be downloaded without signing in, host the files yourself as described in section 4.1 of the [deployment guide](../agent-setup.md), including `manifest.json` and `manifest.json.sig`.

## Remote page viewing (optional)

Once this is on, debug pages your agents ask you to look at open straight from the Debug pages app in the web app. Until then these pages can't be opened, and the app isn't installed automatically.

1. Pick a dedicated domain such as `debug.example.com`, point `*.debug.example.com` at this machine, and get a wildcard certificate that covers `*.debug.example.com`.
2. Add an nginx site for it that forwards every request to the relay. Use the `server` block shown in the Chinese section above, next to the site in `nginx.conf`; it reuses `kite_solo_relay` and `$kite_solo_connection` from that file.
3. Set `KITE_RELAY_TUNNEL_DOMAIN=debug.example.com` on the relay (without `*.`), restart the relay, and reload nginx.
