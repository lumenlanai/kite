# 核心验收环境

部署前从运维单取得测试域名和首个包含 testenv 的正式标签，分别记为 `TESTENV_HOST` 和 `TESTENV_MIN_TAG`。服务器安装 Kite 单人自托管版，只用 linux/amd64 服务端包。开机约两分钟后检查一次发布，运行中每五分钟检查一次。服务器验签并确认网页和 relay 都健康后，才把对应版本提供给已接入的电脑。

## 首次安装

1. 在云鸢运维页核对测试域名所属区域的 Cloudflare 设置并开启 Always Use HTTPS。
2. 为测试站点申请美国硅谷 `us-west-1` 的 `ecs.e-c1m2.large` 抢占实例。选按市价、无保护期、节省停机、40 GiB `cloud_essd_entry`、按流量计费的 EIP，以及网站安全组和强制令牌的实例元数据。先核对 DryRun 和报价，由本人确认后再建机。
3. 运维页显示 SSH 指纹和终端就绪后，在本机的 Kite 仓库核对引导材料。信任根是运维单指定的、经评审且已合入 main 的正式标签所指提交。如果指定标签还没有 testenv，改用其后第一个包含 testenv 的正式标签。在本机设置 `TESTENV_MIN_TAG`，运行下面的命令，然后把四个值记入运维记录。之后从该提交传送引导脚本和发布公钥文件。

   ```bash
   TRUSTED_TAG=${TESTENV_MIN_TAG:?请先设置运维单里的正式标签}
   TRUSTED_COMMIT=$(git rev-parse "refs/tags/$TRUSTED_TAG^{commit}")
   git merge-base --is-ancestor "$TRUSTED_COMMIT" origin/main
   git show "$TRUSTED_COMMIT:deployments/testenv/bootstrap.sh" > bootstrap.sh
   git show "$TRUSTED_COMMIT:lib/release/oss_release_signing_pubkey.pem" > oss_release_signing_pubkey.pem
   BOOTSTRAP_SHA256=$(sha256sum bootstrap.sh | cut -d ' ' -f1)
   PUBLIC_KEY_FINGERPRINT=$(openssl pkey -pubin -in oss_release_signing_pubkey.pem -outform DER | sha256sum | cut -d ' ' -f1)
   FLOOR=$TRUSTED_TAG
   printf '%s\n' "$TRUSTED_COMMIT" "$BOOTSTRAP_SHA256" "$PUBLIC_KEY_FINGERPRINT" "$FLOOR"
   ```

4. 在运维终端用记录里的三个校验值运行引导脚本。它会核对引导材料和发布签名、版本下限及包摘要，再解包并用包内 relay 复验。最后会输出用于申请源站证书的 CSR。

   ```bash
   sudo bash ./bootstrap.sh --domain "${TESTENV_HOST:?请先设置运维单里的测试域名}" \
     --public-key ./oss_release_signing_pubkey.pem \
     --bootstrap-sha256 "$BOOTSTRAP_SHA256" \
     --key-fingerprint "$PUBLIC_KEY_FINGERPRINT" --floor "$FLOOR"
   ```

5. 用 CSR 申请 Cloudflare Origin CA 证书。将证书写到源站 `/etc/nginx/certs/web.pem`，运行 `sudo nginx -t && sudo nginx -s reload`。EIP 保持不变，私钥留在源站。
6. 将测试域名的代理 A 记录指向 EIP。开启 Full (strict) 和全局 Authenticated Origin Pulls（zone 设置 `tls_client_auth=on`）。确认 Cloudflare 已发送客户端证书后，将源站 `/etc/nginx/kite-testenv/aop.conf` 改成 `ssl_verify_client on;`。运行 `sudo nginx -t && sudo nginx -s reload`。
7. 从外部访问 `https://<测试域名>/solo-auth/status`，首次开通应看到 `{"initialized":false}`。核对错误 SNI 握手失败，错误 Host 和缺少 AOP 客户端证书的直连也被拒绝。
8. **仅由管理员本人完成。** 在云鸢运维页打开服务器终端，执行下列命令，直接把读到的设置码填入测试站点并设置管理员密码。设置码只留在该终端与测试站点输入框。完成前，版本拉取器不会重启 relay。

   ```bash
   sudo grep -aEi '设置码|setup code' /var/lib/kite-testenv/private/relay.log | tail -1
   ```

9. **仅由管理员本人完成。** 打开测试站点的「设备 → 添加电脑 → Linux」，在运维终端里以 `kite-agent` 执行站点给出的单次安装命令。以下命令先进入该账号，再粘贴站点命令。

   ```bash
   sudo -iu kite-agent
   export XDG_RUNTIME_DIR="/run/user/$(id -u)"
   export KITE_INSTALL_DIR="$HOME/.local/bin"
   ```

   在自己的 Ubuntu 电脑接入时，可以单建 `kite-accept` 用户并开启 linger，再从该用户执行测试站点命令。

10. 初始化后查看 `https://<测试域名>/kite-testenv/latest.json`，检查 `tag` 和 `result`。在站点监控中登记状态检查和发布后 20 分钟内跟随最新正式标签的检查，读取第一份网站入站规则对照，再把回执归档。

## 配置与安全

- 系统单元由引导脚本安装。刷新单元时重新执行已核对的引导脚本。站点域名在 `/etc/kite-testenv/domain`，relay 配置在同目录的 `relay.env`，电脑端自动更新版本由 `daemon-version.env` 管理。
- 入口由阿里云安全组限制。443 接受 Cloudflare IPv4，22 接受云鸢 relay 的 SSH 出口。nginx 拒绝未知 SNI 和 Host，并校验 Cloudflare 回源客户端证书。本机健康检查单独监听 `127.0.0.1:8788`。
- 共享 AOP CA 识别 Cloudflare 网络。其他 Cloudflare 账户也可能尝试指向同一源站。站点通过专用域名的 SNI 与 Host 白名单和 Full (strict) 源站证书校验约束回源，仍有共享 CA 无法绑定特定 Cloudflare 账户的边界。
- 数据库和 relay 监听本机。测试电脑账号没有 sudo 或 Docker 权限；开机防护规则限制该账号访问元数据、relay 和 MySQL 的本机端口。源站、库和加密密钥留在服务器。
- 固定回源材料（UTC 2026-12-10，SHA-256 对应文件原样字节）：
  - `cloudflare-ips.json` · `f3d0a35768afd4a9a8307aa1033d50b9fa011b73836c9235c170aa31acac5efd`。[Cloudflare IP API](https://api.cloudflare.com/client/v4/ips)
  - `cloudflare-aop-ca.pem` · `c14fed0ce5210db0719fea11d1f10b33750dc17d609aeaf47c75e9eff0d7b843`。[Cloudflare 全局 AOP 公共 CA](https://developers.cloudflare.com/ssl/static/authenticated_origin_pull_ca.pem)
  - MySQL 镜像 · `mysql:8.0.13@sha256:a89f2e9c8fab518db0cb0a5ef7dbadcd219b13545e3b7381ae75b4a4f2763e18`。[MySQL 官方镜像标签](https://hub.docker.com/_/mysql/tags?name=8.0.13)

## 候选版本

默认只装正式版。要验收某个候选版，在环境里写明它的确切标签，再启动拉取：

```bash
printf '%s\n' "${CANDIDATE_TAG:?请先设置候选标签}" | sudo tee /etc/kite-testenv/candidate >/dev/null
sudo systemctl start kite-testenv-pull.service
```

没有登录入口的环境，由开机脚本执行同样两步。

- 文件为空或只有换行等于没有写明，照常只跟正式版。
- 只取文件里写的标签，不找最新版。签名、版本下限和包摘要照常核对，任何一项不过都不部署。
- 删掉 `/etc/kite-testenv/candidate` 后恢复只跟正式版。它和 `/etc/kite-testenv/pin` 不能同时存在。
- 准入用机器上已装的程序。已装版本太旧、认不得候选版时不部署，回执写 `not_admitted`。
- 首次安装直接装候选版时，给引导脚本加 `--candidate <候选标签>`。引导脚本在站点可访问之前失败，原因只出现在它自己的输出里。

### 做成镜像

镜像里停用自动拉取的定时器（停用即可，不要屏蔽），否则开机脚本写入候选标签之前，它会先去取最新正式版：

```bash
sudo systemctl disable --now kite-testenv-pull.timer
```

## 回执

`/kite-testenv/latest.json` 是最新一次结果，`/kite-testenv/index.json` 是最近 20 次。两者都发布版本、完成时间、结果、健康检查、电脑端更新状态、跳过的标签和摘要。每次操作用唯一的 `attemptId` 识别。

- `installed` 表示服务端已切换。此时 `daemonRelease=not_ready` 表示尚未看到电脑端更新包就绪，服务端继续运行。
- `rolled_back` 表示新版未通过健康验证，旧版已恢复。若回执显示 `daemonAhead=true`，已升级的电脑可能仍在用新版。
- `verify_failed` 表示签名或包校验失败。该标签会被拉黑。`exhausted` 表示已拉黑或用完两次尝试。
- `download_failed`、`stage_failed`、`stop_failed`、`backup_failed` 分别指下载、预部署、停服或备份阶段失败。`interrupted` 表示该次操作中断后已处理。`broken` 表示自动恢复失败，拉取器停止切换版本。
- `not_deployed` 只出现在写明了候选版的环境，表示还没开始部署就停下了。`reasonCode` 取 `candidate_invalid`（标签写得不对）、`config_conflict`（同时钉了版）、`download_failed`（查询发布失败）、`not_published`（这个标签没有公开发布：不存在、仍是草稿或标签不符）、`not_admitted`（低于版本下限、低于已装版本，或已装版本太旧）、`waiting_setup`（站点没有就绪）、`health_timeout`、`reclaim_notice` 或 `broken`。
- 其余结果的 `reasonCode` 固定取 `none`、`download_failed`、`asset_missing`、`verify_failed`、`stage_failed`、`nginx_test_failed`、`stop_failed`、`dump_failed`、`restore_check_failed`、`health_timeout`、`rollback_failed`、`interrupted`、`reclaim_notice` 或 `attempts_exhausted`。严重程度取 `info`、`warn` 或 `security`。

需要排查时，在终端查阅 `/var/lib/kite-testenv/private/receipts/` 下对应 `attemptId` 的一份回执。准备阶段的心跳在 `/var/lib/kite-testenv/state/heartbeat.json`，例如 `waiting_setup` 或 `reclaim_notice`。源站保留最近 100 份本地回执。

## 钉版与回退

先核对目标为正式标签，且至少等于 `/var/lib/kite-testenv/state/floor` 中的版本。用下面的命令钉版，替换成目标版本，再查看回执。

```bash
printf '%s\n' "${TARGET_TAG:?请先设置目标正式标签}" | sudo tee /etc/kite-testenv/pin >/dev/null
sudo systemctl start kite-testenv-pull.service
```

状态机会先停 relay、备份并试还原，再切换。健康检查失败时，先停 relay，恢复三条软链与电脑端版本文件。新版可能做过迁移时，重建 `kite` 数据库并导入本次备份，再启动并检查旧版。备份在 `/var/lib/kite-testenv/backup/`，保留最近三份。若降级需要手工使用历史备份，先核对版本与时间，停 relay，重建空库，导入已核对的备份，再启动并检查旧版。数据库恢复会撤销备份之后的修改。

已升级的电脑会继续使用已装版本。需要降级时，由本人在旧版站点重新生成安装命令并在对应电脑重装。完成钉版检查后，删除 `/etc/kite-testenv/pin` 即可恢复自动跟进。要暂停自动跟进，运行 `sudo systemctl disable --now kite-testenv-pull.timer`，站点会继续使用当前版本。

## 停机恢复或释放

抢占停机后，在运维页确认报价并开机。等实例为 Running 后核对原 EIP、SSH 指纹和终端连接。等恢复单元完成，再核对站点与版本回执。换区恢复时先保留旧盘，等新机联通和验收完成，再确认是否释放旧盘。

释放整个环境前，先把所需回执与恢复材料存好。在云鸢运维页列出实例、磁盘、EIP、代理记录和 Origin CA 证书供本人确认，确认后逐项移除或释放。根域名保留。
