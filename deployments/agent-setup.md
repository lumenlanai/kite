# Deploying Kite: a guide for coding agents

The release also includes `kite-server-linux-amd64.tar.gz`. See the [test environment runbook](testenv/README.md) for setup.

This file is written for a coding agent (Claude Code, Codex, or similar) that a user has asked to deploy Kite for them. Its canonical address is `https://raw.githubusercontent.com/lumenlanai/kite/main/deployments/agent-setup.md`. The same facts, written for people, are in `deployments/nginx/README.md` and in the "Deployment" and "Build and test" sections of `README.en.md`.

## 1. What you are going to deliver

When you are done, the user has all of this:

1. A working HTTPS address for their own Kite site.
2. An administrator password that the user chose and typed in personally, and a successful sign-in at `/login`.
3. At least one of the user's computers connected and shown as online in the site.

This is the single-user, self-hosted edition: one `kite-relay` (the server), one administrator account, and a `kite-daemon` on each computer the user connects. Computers connect outward to the site, so they need no public address and no inbound port.

Work in order. Each step ends with a check; do not move on until the check passes. If a check fails, show the user the failing output and stop. Do not guess at fixes that this guide does not describe.

## 2. Ask the user first

Collect these before you change anything. Tell the user why each one is needed.

| Ask for | Why you need it |
| --- | --- |
| The server and how you can log in to it (address, account, key or other way in) | `kite-relay` and nginx run on one machine. You need write access to `/usr/share/nginx/html/`, `/etc/nginx/certs/` and the nginx site configuration. |
| The domain name for the site | It goes into the certificate and into three relay variables (`KITE_RELAY_WEB_ORIGINS`, `KITE_RELAY_WEB_APP_BASE_URL`, `KITE_RELAY_INSTALL_BASE_URL`). One HTTPS domain serves the web app, the API and the WebSocket. |
| Whether the domain's DNS already points at the server, and whether port 443 is reachable from the user's computers | The site listens on 443 only. Changing DNS is the user's job (see section 7). |
| How the HTTPS certificate will come: existing certificate and key files, or the user's own process for getting one | The site needs a certificate and a private key at `/etc/nginx/certs/web.pem` and `/etc/nginx/certs/web.key`. This guide only covers placing them there. |
| The MySQL connection string | Kite needs MySQL; the tested version is in `deployments/mysql-version` (currently `8.0.13`). Without `KITE_RELAY_DB_DSN` the relay starts only for development: no computer can be connected, and a restart loses the administrator and all data. If the user has no database, install one on the server (on Ubuntu 24.04: `sudo apt install mysql-server`, then create an empty database with `CREATE DATABASE kite CHARACTER SET utf8mb4;` and a user that can use it). The relay creates its tables on first start. Note that `apt install mysql-server` does not install the tested version: on Ubuntu 24.04 it installs a newer 8.0 release (8.0.46 when this guide was last checked; `SELECT VERSION();` shows yours). A full setup on 8.0.46 created all tables and connected computers, but only the version in `deployments/mysql-version` is the one Kite is tested against. If the user wants exactly that version, run it as a separate MySQL server (for example the `mysql:<version>` container image) and tell the user which one you chose. |
| Which computers to connect, and how you can run commands on each (you run locally on it, or you log in to it) | The `kite-daemon` installer runs on each of those computers, as the user who signs in there. |

Also check, and tell the user if anything is missing: a Go toolchain, `pnpm` with Node.js 22, and an nginx build that includes `http_sub_module`. On a clean Ubuntu 24.04: `sudo apt install golang-go nginx` (Go then fetches the version named in `go.mod` by itself; this needs internet access); install Node.js 22 from the official `node-v22.*-linux-x64.tar.xz` and check it against the published `SHASUMS256.txt`; then `npm i -g pnpm@9.15.0`. Work from a checkout of this repository.

## 3. Server steps

Run these on the server.

### 3.1 Build the web app and the relay

```bash
cd web
pnpm install
pnpm build
cd ..
go build -o kite-relay ./cmd/kite-relay
```

Check: `web/dist/index.html` exists, and `./kite-relay` is an executable file.

### 3.2 Install the web files and nginx configuration

1. Copy the contents of `web/dist/` to `/usr/share/nginx/html/`. Keep `index.html` exactly as built; nginx writes the runtime settings into it.
2. Put the certificate at `/etc/nginx/certs/web.pem` and the private key at `/etc/nginx/certs/web.key`.
3. Install `deployments/nginx/nginx.conf` as the site configuration. On Ubuntu or Debian, copy it to `/etc/nginx/conf.d/kite.conf` and remove the default site (`/etc/nginx/sites-enabled/default`).

Check: `nginx -t` succeeds. Then start nginx if it is not running (`sudo systemctl start nginx`), or reload it (`sudo nginx -s reload`).

### 3.3 Start the relay

Set these environment variables for `kite-relay`, then start it on the same machine as nginx. Replace `https://<domain>` with the site's HTTPS address.

```bash
KITE_RELAY_ADDR=127.0.0.1:8789
KITE_RELAY_WEB_ORIGINS=https://<domain>
KITE_RELAY_WEB_APP_BASE_URL=https://<domain>
KITE_RELAY_INSTALL_BASE_URL=https://<domain>
KITE_RELAY_TRUSTED_PROXIES=127.0.0.1
KITE_RELAY_OP_PASSWORD_REQUIRED=true
KITE_RELAY_ENCRYPTION_KEY=<generated, see below>
KITE_RELAY_SECRET_HMAC_KEY=<generated, see below>
GIN_MODE=release
KITE_RELAY_DAEMON_VERSION=<release tag, see section 4.1>
KITE_RELAY_DAEMON_AUTOUPDATE=1
# KITE_ADDON_INDEX_URL: copy this line as it is from internal/relay/.env.example (see below)
```

- `KITE_ADDON_INDEX_URL` is the plugin directory that the Plugins page lists from. Set it by copying the line from `internal/relay/.env.example` in the release tag you are deploying. The relay reads the directory file and its signature over HTTPS when it starts, every 6 hours, and when you check for updates, and downloads a plugin package from the address the directory gives when you install or update one. These are plain download requests; no account data or conversations are sent. You can point it at another directory, or leave it empty to turn the directory off (the Plugins page then offers nothing to add). A deployment set up before this line was added has to add it itself and restart the relay.
- `KITE_RELAY_ADDR` makes the relay listen on the local machine only (its default is `0.0.0.0:8789`); nginx forwards to `127.0.0.1:8789`.
- `KITE_RELAY_TRUSTED_PROXIES` lets the relay count failed logins by the real client address that nginx passes on.
- `KITE_RELAY_OP_PASSWORD_REQUIRED=true` requires the operation password for high-risk actions. Keep it set on for new self-hosted installations; leaving it unset defaults to on only when `KITE_RELAY_ENV=prod` and to off in development. Existing installations keep their current setting.
- `KITE_ADDON_DIR` is where plugin data and cached packages live. When it is unset the relay keeps an existing `addons` directory beside the binary, and otherwise uses a directory under the relay user's home so the service account can write it.
- Personal deployments allow private upstreams in the user scope for MCP services and plugin downloads. Set `KITE_RELAY_MCP_PRIVATE_UPSTREAMS=none` to disable private access or `KITE_RELAY_MCP_PRIVATE_ALLOWLIST` to limit it to specific addresses or networks. The relay always blocks loopback, link-local, and cloud metadata addresses. Public plugin downloads require HTTPS.
- Set `KITE_RELAY_DB_DSN`, for example `kite:<password>@tcp(127.0.0.1:3306)/kite?charset=utf8mb4&parseTime=true&loc=UTC`. Do not write the password into files that are committed or shared, and do not print it in logs you show back. If the relay log says `No database configured`, stop: computers cannot be connected until this is set.
- **Required: generate and set the two encryption keys before the relay first starts.** The site tells users that keys they enter (for example a coding agent's API key) are stored encrypted; that is only true when both `KITE_RELAY_ENCRYPTION_KEY` and `KITE_RELAY_SECRET_HMAC_KEY` are set. With either one missing, the relay stores those secrets in the database unencrypted. Each value is 32 random bytes in base64. Generate two different values:

  ```bash
  openssl rand -base64 32   # value for KITE_RELAY_ENCRYPTION_KEY
  openssl rand -base64 32   # value for KITE_RELAY_SECRET_HMAC_KEY
  ```

  Instead of putting a value in the environment, you can put it in a file readable only by the relay's user and point `KITE_RELAY_ENCRYPTION_KEY_FILE` / `KITE_RELAY_SECRET_HMAC_KEY_FILE` at it. Treat both values like the database password: do not commit them, share them or print them in logs you show back. Ask the user to keep a copy somewhere safe off the server. **If these keys are lost or changed, everything saved with them can no longer be read**: the database backup alone is not enough, and every key users entered on the site has to be entered again.

  Check: the relay's startup log contains `敏感数据加密已启用`. If it says `未配加密密钥，敏感数据明文落库` (the line names the missing variables), stop and fix the keys before going on.
- `GIN_MODE=release` keeps the relay's request log short; without it the relay prints a development-mode warning and every route at startup.
- Computers install `kite-daemon` from a download location that the relay announces through `KITE_RELAY_DAEMON_RELEASE_BASE`. It must be set before section 4 can work. See section 4.1.

The relay must keep running after your session ends. This repository ships no service unit; use the server's own service manager, with the variables above in its environment.

Check:

- `curl http://127.0.0.1:8789/healthz` answers with `{"ok":true}`, and `curl http://127.0.0.1:8789/readyz` reports ready.
- `curl https://<domain>/solo-auth/status` answers with `{"initialized":false}` on a fresh install.
- On a fresh install the relay's startup output contains a line like `Kite setup code: <code> (enter it when you first open the web page to set up the admin; ...)`. Find it in the relay's log or console output. If you restart the relay before setup is finished, a new code is generated and the old one stops working.

### 3.4 Create the administrator account (the user does this)

Give the user the site address and the setup code, and ask them to do the following themselves in a browser (this is covered again in section 7):

1. Open `https://<domain>/`. On first visit the site shows the setup page.
2. Enter the setup code, and choose an administrator password of at least 12 characters.
3. Later, sign in at `https://<domain>/login`. The password can be changed from the avatar menu.

Do not choose the password for the user, do not ask the user to read it out to you, and do not call the setup endpoint yourself.

Check: `curl https://<domain>/solo-auth/status` now answers `{"initialized":true}`, and the user confirms they can sign in at `/login`.

If the user later forgets the password, on the relay machine run `kite-relay admin-reset` with the relay's database settings (`KITE_RELAY_DB_DSN`) in the environment; the user types the new password twice when prompted.

## 4. Connect a computer

### 4.1 Make the daemon downloadable

By default, set `KITE_RELAY_DAEMON_RELEASE_BASE=https://github.com/lumenlanai/kite/releases` on the relay to use the [desktop programs published by Kite](../.github/workflows/release.yml). This only works while that repository's releases can be downloaded without signing in. Check first with `curl -fsSIL https://github.com/lumenlanai/kite/releases/latest/download/kite-daemon-linux-amd64`; if it does not end in `200` (for example `404` because the repository is not public), host the files yourself as described below. Set `KITE_RELAY_DAEMON_VERSION` to the release tag the computers should run. With `KITE_RELAY_DAEMON_AUTOUPDATE=1`, connected computers update themselves to that tag; leave `KITE_RELAY_DAEMON_VERSION` empty only if you do not want automatic updates (new computers then get the latest release the relay has verified). Restart the relay after changing these settings.

`KITE_RELAY_DAEMON_MIN_VERSION` is optional: it is the oldest version a computer may run and still be used. When `KITE_RELAY_DAEMON_VERSION` is set and this is not, it is the oldest version the relay works with (`daemonMinVersionFloor` in [config.go](../internal/relay/config.go)); when neither is set, there is no minimum. Set it only to require something newer. It cannot be lower than that oldest version or higher than `KITE_RELAY_DAEMON_VERSION`. A computer below the minimum cannot be used until it updates, even with `KITE_RELAY_DAEMON_AUTOUPDATE` off, and it updates to the latest published release, which may be newer than `KITE_RELAY_DAEMON_VERSION`. If you host the files yourself and have such computers, also put the latest release's files under `kite-releases/latest/download/`.

Check: within about three minutes of the restart, the relay's log contains `电脑端自动更新已就绪` / `Automatic computer updates are ready`. If it says `电脑端自动更新暂未开始` / `Computers will not update automatically yet`, the line says what to fix; connected computers keep working on their current version.

The relay's [shell installer](../internal/relay/installtmpl/install.sh.tmpl) and [PowerShell installer](../internal/relay/installtmpl/install.ps1.tmpl) download two files per operating system and architecture, named `kite-daemon-<os>-<arch>` and `kite-launcher-<os>-<arch>` (on Windows with a `.exe` suffix), from:

- `<KITE_RELAY_DAEMON_RELEASE_BASE>/download/<version>/<file>` when `KITE_RELAY_DAEMON_VERSION` is set to `<version>`, or
- `<KITE_RELAY_DAEMON_RELEASE_BASE>/download/<latest tag>/<file>` when it is not. The relay reads the latest tag from `<KITE_RELAY_DAEMON_RELEASE_BASE>/latest/download/manifest.json`.

Before it installs anything, the script checks both files against the release's signed manifest. The relay must be able to download that manifest and its signature from the same address. If it cannot verify them, or a file does not match, the script says why and installs nothing. By default only programs from Kite's signed releases pass this check; to install programs you build yourself, follow the steps below. A release whose manifest does not list `kite-launcher` cannot be installed this way; choose a newer one.

`<os>` is `linux` or `darwin` and `<arch>` is `amd64` or `arm64` for the shell script. If `KITE_RELAY_DAEMON_RELEASE_BASE` is empty, the script stops and says so.

If you need to host the files yourself, the simplest place is the same nginx site. Put **all** files of the release, including `manifest.json` and `manifest.json.sig`, under `/usr/share/nginx/html/kite-releases/download/<tag>/` (for example with `gh release download <tag> -R lumenlanai/kite -D <that directory>`), make them readable by nginx (`chmod 644` on the files; otherwise nginx answers `403` and the installer stops with a download error), then set `KITE_RELAY_DAEMON_RELEASE_BASE=https://<domain>/kite-releases` and `KITE_RELAY_DAEMON_VERSION=<tag>`. The address must start with `https://` and the files must be served from that same address, not redirected to another host. The same certificate covers the downloads. Computers installed from this address also take their updates from it. If you later change `KITE_RELAY_DAEMON_RELEASE_BASE`, run a newly generated install command once on each connected computer.

#### Programs you build yourself

The relay can check your own programs with your own key. Do steps 1–3 on a Linux computer you build on; the private key never goes to the server.

1. Make a key pair once, and keep the private key somewhere safe:

   ```bash
   openssl genpkey -algorithm ed25519 -out ~/kite-site-signing.key
   openssl pkey -in ~/kite-site-signing.key -pubout -out ~/kite-site-signing.pub
   chmod 600 ~/kite-site-signing.key
   ```

2. In a checkout of this repository, build both programs for all six platforms. Stamp the version into both, and use the same tag for `KITE_RELAY_DAEMON_VERSION`:

   ```bash
   tag=<tag>
   out="$PWD/dist"
   mkdir -p "$out"
   for os in linux darwin windows; do
     for arch in amd64 arm64; do
       ext=""; if [ "$os" = windows ]; then ext=".exe"; fi
       CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -ldflags "-X main.daemonVersion=$tag" -o "$out/kite-daemon-$os-$arch$ext" ./cmd/kite-daemon
       CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -ldflags "-X main.launcherVersion=$tag -X main.launcherBuildRef=$tag" -o "$out/kite-launcher-$os-$arch$ext" ./cmd/kite-launcher
     done
   done
   ```

3. Sign the list of those 12 files:

   ```bash
   (cd "$out" && sha256sum kite-daemon-* kite-launcher-* > SHA256SUMS)
   KITE_RELEASE_SIGNING_KEY="$(cat ~/kite-site-signing.key)" go run ./tools/releasesign sign -assets programs -public-key ~/kite-site-signing.pub \
     -dist "$out" -version "$tag" -sums "$out/SHA256SUMS" -sums-sha256 "$(sha256sum "$out/SHA256SUMS" | cut -d' ' -f1)"
   ```

4. Copy everything in `dist/` to `<download directory>/download/<tag>/` on the server, as described above. If you leave `KITE_RELAY_DAEMON_VERSION` empty, copy `manifest.json` and `manifest.json.sig` to `<download directory>/latest/download/` as well.
5. Copy only `kite-site-signing.pub` to the server and set `KITE_RELAY_INSTALL_PUBLIC_KEY_FILE` to its path, then restart the relay. The relay then accepts only lists signed with your key for new computers, not Kite's. It does not start if the file cannot be read or is not a public key.

Programs you build yourself do not update themselves; to update them, build and sign the new version, put it in place, and run a newly generated install command on each computer.

Any tag you pin in `KITE_RELAY_DAEMON_VERSION` must not be older than the oldest version the relay works with (`daemonMinVersionFloor` in [config.go](../internal/relay/config.go)). Otherwise the relay does not start, and its error names the version to use.

Verify both downloads for each platform the user wants to connect. For Linux amd64, run `curl -fsSIL <KITE_RELAY_DAEMON_RELEASE_BASE>/download/<tag>/kite-daemon-linux-amd64` and repeat with `kite-launcher-linux-amd64`.

### 4.2 Run the installer on each computer

Ask the user to sign in to the site, open **Devices**, choose **Add a computer**, and pick the computer's system. The site shows a one-line command that carries a single-use code; it works for 15 minutes and connects one computer. Generating a new one makes the previous command stop working. If you have an agent connection to the site, you can get the same command with the `kite_get_install_command` tool instead.

Run that exact command on the computer, as the user who signs in there, not as root. Do not save the command anywhere and do not reuse it.

What the script does: it installs `kite-launcher` and `kite-daemon`, writes the daemon's configuration, registers a per-user service that starts at login, connects the computer with the code, and checks whether coding agent CLIs such as Claude Code or Codex are installed, printing the official install line for ones it does not find. It never installs them silently.

DeepSeek is different: install it from the site (open the computer on **Devices**, then **Coding tools** → DeepSeek). The site installs it with everything it needs, so the computer does not need Node.js for it. A `dsh` the user installed some other way (for example with npm) is not used, and the installer does not count it.

If the command says it has expired or was already used, ask the user to generate a new one on the site and run it again.

With `KITE_RELAY_DAEMON_AUTOUPDATE=1`, connected computers update themselves: change `KITE_RELAY_DAEMON_VERSION` to a newer tag (and, when you host the files yourself, put that tag's files in place first), then restart the relay. A computer waits while its conversations are working. Computers that the site marks "Update manually" were connected with an older install command and do not update themselves. Generate a new command on the site and run it on that computer once. It only updates the programs and keeps the computer connected, so no new authorization is needed; after that the computer updates itself.

When you upgrade the server, also change `KITE_RELAY_DAEMON_VERSION` to the computer program version you want new computers to install (a release whose manifest lists both `kite-daemon` and `kite-launcher`) and, when you host the files yourself, put that tag's files in place first. A relay still pinned to an older version makes the install command stop and ask for an administrator.

If the computer was connected before but no longer shows up, or stays offline (for example after it was removed from the site, or the site's database was rebuilt), run `kite-daemon logout` on that computer first, then run a newly generated command.

Check, in this order:

- `kite-daemon status --json` on that computer shows `"enrolled":true`. If it shows `"enrollProblem":"code_rejected"`, the code had expired or was used; generate a new command.
- The installer printed that the computer is connected.
- The user sees the computer listed as online in the site.
- For logs: `journalctl --user -u kite-daemon -f` on Linux, `log stream --predicate 'process == "kite-daemon"'` on macOS.

Linux computers without a desktop keyring are supported: the daemon keeps its credentials in a file readable only by that user. If `kite-daemon status` says the keyring is locked and an unlock prompt is on the screen, ask the user to enter the password and run the command again. On a computer where nobody signs in to a desktop, add the line `KITE_DAEMON_CRED_STORE=file` to the end of `~/.config/kite/daemon.env` and run the command again.

On a Linux server, the computer reconnects after a reboot only if "linger" is on for that user. If the installer prints a `sudo loginctl enable-linger <user>` line, that step needs an administrator (section 7). If it prints nothing about linger, it is already on.

Repeat 4.2 for every computer the user named in section 2.

## 5. Final verification

Before you tell the user it is finished, confirm each of these and report the result of each:

1. `https://<domain>/` opens the web app over HTTPS with a valid certificate.
2. `https://<domain>/solo-auth/status` answers `{"initialized":true}`.
3. The user has signed in at `https://<domain>/login`.
4. At least one computer is online in the site.
5. nginx and the relay are both set up to keep running (section 3.3).

Then give the user: the site address, the list of connected computers, and where the relay's environment and logs live.

## 6. Quick reference

| Item | Value |
| --- | --- |
| Web files | `/usr/share/nginx/html/` (from `web/dist/`) |
| Certificate and key | `/etc/nginx/certs/web.pem`, `/etc/nginx/certs/web.key` |
| nginx site configuration | `deployments/nginx/nginx.conf` (listens on 443; forwards to `127.0.0.1:8789`) |
| Relay address | `KITE_RELAY_ADDR=127.0.0.1:8789` |
| Web paths forwarded to the relay | `/solo-auth/`, `/api/` (to `/v1/`), `/ws/v1/web/connect`, `/v1/`, `/install`, `/install.ps1` |
| Password reset | `kite-relay admin-reset` (needs `KITE_RELAY_DB_DSN`) |
| Database version | `deployments/mysql-version` |
| Automatic computer updates | KITE_RELAY_DAEMON_VERSION=<tag> and KITE_RELAY_DAEMON_AUTOUPDATE=1 on the relay |
| Operation password | KITE_RELAY_OP_PASSWORD_REQUIRED=true on new self-hosted installations |

## 7. What only the user can do

Stop and ask the user to do these themselves. You must not do them for the user, and you must not work around them.

- Paying for anything: a server, a domain, a certificate, a database service.
- Changing DNS records for the domain, or any change in the user's registrar or cloud console that needs their account.
- Typing the administrator password, and choosing it. Do not store it, and do not ask the user to paste it into the conversation.
- Entering a sudo or administrator password on a computer, and confirming an administrator prompt (on Windows the installer may ask for one confirmation to add a security exclusion; the user decides), including `sudo loginctl enable-linger <user>` on a Linux server.
- Generating the install command on the site, unless you have an agent connection to the site.
- Signing in to a coding agent CLI that the user installs on a computer, and installing third-party tools from the vendors' own install lines.
- Opening ports at a hosting provider or firewall that you cannot change with the access the user gave you.

If anything in this guide does not match what you see on the machine, report the difference to the user instead of improvising.
