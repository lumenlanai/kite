# release 签名测试固件（DEV-ONLY）

本目录的 `DEV_ONLY_signing_key.pem` 是云鸢 daemon 自更新的**开发用** ed25519
私钥，配 `release_signing_pubkey.pem`（与 `apps/kite-daemon/release_signing_pubkey.pem` 同一把，
编译进 daemon）。

**用途**：让签名 → 验签全链路自验（`internal/release` 单测、`kite-sign verify`、WS-4 daemon 验签
U1 本地真栈）任何人 / CI 可复现——无需生产私钥。

## 🚨 红线

- **此私钥仅供开发 / 测试，绝不用于生产发布**。它已入库 = 公开，任何人都能用它签「合法」清单。
- **生产开启自更新前**（自更新默认关）必须：
  1. `go run ./cmd/kite-sign keygen -out-dir /secure/tmp` 生成**生产**密钥对；
  2. 私钥 → CI `production` environment secret `KITE_RELEASE_SIGNING_KEY`（物理隔离 relay）；
  3. 公钥替换 `apps/kite-daemon/release_signing_pubkey.pem` + `internal/release/testdata/release_signing_pubkey.pem`；
  4. 重新编译 daemon。
