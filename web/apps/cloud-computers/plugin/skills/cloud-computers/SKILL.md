---
name: cloud-computers
description: 查看和操作用户的云电脑：新建、开机、关机、重启、改名、导出、恢复、删除。用户提到云电脑，或要找回、下载、清理云电脑上的文件时先读。
---

# 云电脑使用规范

界面和智能体操作的是同一批云电脑。用户想自己看，用 `kite_open_app`（`name: "cloud-computers"`）取地址交给用户。

## 查看

1. `kite_list_containers` 列出全部云电脑，每台带 `containerId`、`name`、`agent`、`channel`、`state`、`savedAt`。
2. `kite_get_container`（`containerId`）看一台的现状，另有 `disk`、`idleDeadline`、`archiveDeadline`。时间是毫秒时间戳。
3. `state`：`starting` 正在开机，`running` / `idle` 已开机，`saving` 正在保存，`stopped` 已关机，`archived` 已归档。其它值不要猜，再读一次；仍不明就如实告诉用户。
4. 对用户说名字，不说编号。操作前先读现状，已经是目标状态就不再操作。

## 新建与开机：先说明可能产生费用

1. 先告诉用户开机后可能产生费用，得到明确同意再继续。
2. `kite_create_container`（`agent`、`channel`、`idempotencyKey`，可选 `name`）建好后是关机状态。`channel` 为 `platform`（平台提供模型）或 `byok`（用户自己的密钥）；建好后不能换智能体。重试沿用原来的 `idempotencyKey`。
3. `kite_start_container`（`containerId`）开机。同时能开几台有限制：另一台正开着时，告诉用户是哪一台，由用户决定要不要先关掉它。
4. 需要用户先绑定手机号或确认费用时，请用户在界面里完成，不要反复重试。

## 关机与重启：要有用户指示

`kite_stop_container`、`kite_restart_container` 会先保存文件，但正在进行的对话会停下。没有用户的明确指示不要做。做完再读一次，直到状态变成 `stopped`（重启为 `running` 或 `idle`）才算完成。

## 改名

`kite_rename_container`（`containerId`、`name`），名字 1–40 个字。

## 导出、恢复与删除

1. `kite_export_container` 只对已关机或已归档的云电脑有效，返回临时下载地址 `url`。直接交给用户，不要存进文件或发到别处。
2. `kite_restore_container` 把已归档的恢复成已关机，不会开机。存储空间不够时会失败，告诉用户先腾出空间。
3. 删除会连同里面的全部文件一起删掉，不能恢复。顺序固定：
   - 先关机；
   - 用 `kite_export_container` 导出，请用户确认文件已经拿到，或明确说不需要；
   - `kite_remove_container` 只传 `containerId` 取预览，把名字和后果说给用户；
   - 用户同意后，再带上预览返回的 `confirmationToken` 调用一次。
