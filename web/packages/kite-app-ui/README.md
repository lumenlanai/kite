# kite-app-ui · 云鸢应用界面样式库

给云鸢「应用」搭界面用的官方样式库：令牌、组件、客户端三层。打开时跟着云鸢的深浅主题与语言变化，离开云鸢单独预览也能看。

随云鸢核心的每次发版，作为 Release 附件 `kite-app-ui-<版本>.tgz` 提供；运维应用与模板仓示例都用它。

## 三层

| 层 | 内容 |
|---|---|
| 令牌 `src/tokens.css` | 只定义 `--k-*`，值一律是 `var(<MCP Apps 标准变量>, <默认值>)`。宿主给了标准变量就取宿主的，没给就用默认值（深浅两套）。另有间距（4 的倍数）、字号阶（12 / 13 / 15 / 18）与圆角 |
| 组件 `src/components/*.vue` 与 `src/kite-app-ui.css` | Vue 3 组件和同一套 `k-` 开头的 CSS 类：`KShell`、`KMain`、`KMainHead`、`KRail`、`KRailHead`、`KRailGroup`、`KRailItem`、`KList`、`KRow`、`KTable`、`KTag`、`KButton`、`KTabs`、`KSelect`、`KPicker`、`KDialog`、`KToast`、`KEmpty`、`KFailed` |
| 客户端 `src/kiteApp.ts` | 握手、`callTool`、`callJSON`、`listTools`、`navigate`、`back`、`onRoute`、`onRuns`、`onChange`、`hostOpen`、`saveState`、`openLink`、`applyHostContext`；另导出 `PortTransport` |

不用 Vue 的应用只引 `kite-app-ui.css` 与 `kiteApp.ts`，用同一套类名。

## 怎么用

应用把样式库当源码依赖，和自己的代码一起构建成单个 HTML（脚本、样式内联，图片走 `data:` 地址，不加载任何外部资源）。

```ts
import { createKiteApp, KShell, KRail, KRailItem, KMain, KMainHead, KMainBody } from '@lumenlanai/kite-app-ui'

const app = createKiteApp()      // 加载时立即握手，并在根元素写 data-kite-ui
await app.ready                  // 宿主的主题变量、语言已经写到根元素
const overview = await app.callJSON('kite_get_ops_overview', {})
```

样式库里不含任何界面文案，所有可见文字由应用传入，读屏念的字（`label`）也一样。

发布和验收环境的更新用 `onRuns` 收。它只告诉应用哪一次运行到了第几版，内容要自己重取；只会收到应用看得到的运行。`resync` 为真时和云鸢的连接断过，把开着的内容都重取一次。页面在后台时记下、回到前台再取。

```ts
app.onRuns((runs, resync) => {
  if (resync || runs.some((run) => run.runId === openRunId)) void reload()
})
```

其它内容的变化用 `onChange` 收，一次听一类：`debug`（调试页）、`container`（云电脑）、`action`（会话）、`decision`（等你决定的事）、`fleet`（电脑与对话）。只会收到用户允许这个应用看的那几类。`ids` 是变过的编号，空的表示全部重读；页面在后台时只记下，回到前台再叫一次。

```ts
app.onChange('debug', (ids) => {
  if (!ids.length || ids.includes(openId)) void reload()
})
```

几个组件的约定：

- `KTable`：传 `clickable` 后整行可点，也能用 Tab 走到某一行、按回车触发同一个 `rowClick`；不传时行不可聚焦。单元格里不用再放一个按钮来补键盘操作。
- `KTabs`：右侧 `extra` 的高度固定为 32px，换内容或清空时标签行不变高、标签不位移；里面放高度不超过 32px 的 `KSelect`、`KButton`。
- `KSelect` 用在标签行、标题行里做筛选；`KPicker` 用在弹框的表单里，占满一行。`KPicker` 的清单浮在弹框之上，上下键移动、回车选中、Esc 只收起清单、敲字母跳到对应的一项；`label` 是读屏念的名字，`hint` 是没选时显示的字，`none` 表示可以不选。

用 ext-apps 的 `App` 类写界面时，把传输换成端口通道（一行）：

```ts
await app.connect(new PortTransport(await acceptHostPort()))
```

## 开发规范：与云鸢风格兼容

要求（目录上架审核按此查）：

1. 颜色、字号、圆角、阴影只经令牌（`--k-*` 或标准变量）取，深浅两种主题都要可读。
2. 不画任何像云鸢自己界面的东西——顶栏、确认卡、「等你决定」、登录框；不在应用里要密码或密钥。
3. 提示用浮层（`KToast`），不插进页面挤占内容；新建 / 编辑用弹框；列表多时只在表体内滚动、分页或懒加载；界面不直接显示内部编号与工具名。
4. 不加载外部字体、图片、脚本。
5. 字号 ≥ 12px，可点区域 ≥ 28×28px，键盘可达（Tab 顺序、Esc 关弹框）。

建议：

- 优先用样式库组件；要自定义时在组件外面包一层、用令牌改，不覆盖组件内部类名（升级样式库时不会坏）。
- 品牌色只用在应用自己的图标与少量强调处，主色沿用 `--k-accent`。
- 左侧导航超过 3 项用 `KRail`；只有一屏内容的应用不要左栏。
- 文案守云鸢文案规范：只说用户能感知的结果，不写实现细节。

## 兼容

应用内联了哪一版样式库就一直是那一版；云鸢宿主升级不会改变已装应用的外观。
