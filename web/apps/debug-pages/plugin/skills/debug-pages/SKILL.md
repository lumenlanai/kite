---
name: debug-pages
description: 请用户看一个正在跑的页面，或查看、打开、延长、关闭电脑上的调试页。要给用户看本地服务、处理调试页前先读。
---

# 调试页使用规范

调试页让用户在云鸢里直接看某台电脑上正在跑的网页。用户想自己看全部调试页时，用 `kite_open_app`（`name: "debug-pages"`）取地址交给用户。

## 请用户看页面

1. 先确认服务已经在跑，再用 `kite_ask_to_show` 请用户看，写清页面名和要看的重点。
2. 用户看完留下的圈画图片，用 `kite_read_review_image` 读取。
3. 请求被忽略、撤回或过期后不能再打开；还需要看就重新请求，不反复催。结果用 `kite_list_debug_pages`（`groups: ["ended"]`）查，只保留最近 50 条，按 `nextAfter` 翻页。
4. 不再需要用户看时，用 `kite_dismiss_debug_request`（`requestId`）收掉请求。

## 列出在跑的服务

- `kite_list_listening_ports`（`machineId`）列出一台电脑上的端口，`openable` 为真的才能打开。电脑编号用 `kite_list_machines` 取。
- `status` 为 `unavailable` 表示没读到，不等于没有服务在跑。

## 打开

1. 先用 `kite_list_debug_pages`（`groups: ["waiting", "open"]`）看是不是已经开着。
2. `kite_open_debug_page`（`machineId`、`port`，可带 `path`、`title`）打开；同一端口再次打开会沿用原来那一页并重新计时。
3. `kite_enter_debug_page`（`pageId`）取进入链接：只能用一次，60 秒内有效。链接等于那台电脑上这个端口的访问权，只交给用户本人，不写进档案、消息或日志。
4. 收到 `op_password_required`：已经请用户同意，停下等；用户同意后用同样的参数再调一次。用户拒绝就不再申请。
5. 打不开时用 `kite_check_debug_page`（`pageId` 或 `requestId`，二选一）看状态：`ok` 可用，`connecting` 稍后再试，`ended` 要重新打开，`unknown` 是没能确认。

## 延长

`kite_renew_debug_page`（`pageId`）从现在起重新计时，返回新的 `expiresAt`。只在用户还要继续看时延长。

## 收尾关闭

任务结束时，用 `kite_close_debug_page`（`pageId`）关掉自己打开的页面。关闭后同一编号不能恢复；不是自己打开的，先问用户。
