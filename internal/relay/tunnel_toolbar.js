// 云鸢调试页工具条（按实际使用反馈返修）。
//
// relay 把这一整段注入到经隧道转发的 HTML 页面里。功能面由用户 2026-09-07 定：
//   · 快捷键截图（截完能在图上画形状、写文字）
//   · 快捷键设置（自己定，跨隧道记住）
//   · 重载
//   · 关掉这个调试页
//   · 机器 / 端口 / 还剩多久
// 不做「回到云鸢」——调试页是新标签页打开的，切回去就行。
//
// 三条纪律，因为被看的这一页是**用户正在调试的东西**：
//   ① 整个界面塞进 closed Shadow DOM，页面的 CSS 进不来、工具条的样式也出不去；
//   ② 除了快捷键那一个 keydown，不往 document 上挂任何东西，且只在命中组合时才拦截；
//   ③ 默认收起成一个小圆点，点开才展开。
//
// 这一轮修的是「真拿它验收时挡路的那些事」：
//   · 圆点能拖到任何一角（位置按账号记住），面板朝**视口内侧**展开——贴右边就往左弹、贴底就往上弹；
//   · 「截图」按钮此前压根没接事件，点了永远没反应（快捷键失灵时它本该是唯一的兜底入口）；
//   · 快捷键按 `e.code` 认键（与键盘布局、修饰键改写字符无关），默认组合避开被浏览器吃掉的那个；
//   · 机器那一行显示**机器名**，不再摆 `m_5f1e…` 这种内部 id；
//   · 「交给对话」搬进独立弹框：选完就关，主面板不再被一长串对话列表占住；
//   · 截完一帧立刻停掉屏幕共享——Chrome 的「正在共享此标签页」横条会一直压着被调试的页面。
(function () {
  if (window.__kiteDebugToolbar) return
  window.__kiteDebugToolbar = true

  var cfg = window.__KITE_DEBUG__ || {}
  var prefs = cfg.prefs || {}
  var zh = (navigator.language || '').toLowerCase().indexOf('zh') === 0

  var T = zh ? {
    machine: '机器', port: '端口', left: '还剩', expired: '已到期',
    openWindow: '在独立窗口打开', popupBlocked: '请允许弹出窗口后重试', openFailed: '打开失败，请重试',
    shot: '截图', reload: '重载', close: '关闭这个调试页', closing: '正在关闭…',
    keys: '快捷键', keysHint: '按下新的组合键', keysSaved: '已保存', keysRecord: '点这里改',
    shotFail: '这个浏览器不支持网页内截图。可以用系统截图，然后把图片粘贴到这里。',
    shotDenied: '没有拿到画面。再按一次并在弹出的选择里选「这个标签页」。',
    rect: '方框', arrow: '箭头', text: '文字', undo: '撤销', done: '完成', cancel: '取消',
    typeHere: '写点什么', notes: '问题清单', noNotes: '还没有记录。按快捷键截图开始。',
    del: '删除', pasteHint: '也可以直接粘贴一张图',
    pickHint: '拖出要截的范围（Esc 取消）', again: '重选',
    copied: '已复制到剪贴板', copyFail: '复制不了，图还在下面的清单里',
    give: '交给对话', giveHint: '填进输入行，你自己按回车发', noTargets: '这个账号名下现在没有在跑的对话',
    sending: '正在填…', sent: '已填进输入行，去那个终端里看一眼', thisMachine: '本机',
    errNotFound: '这个对话已经不在了', errEnded: '这个对话已经结束了',
    errOffline: '那台机器现在不在线', errUpgrade: '那台机器上的云鸢需要先更新',
    errSend: '没填进去，请重试',
    newChat: '起一个新的', starting: '正在起…', offline: '不在线',
    errScope: '这台机器没授权用这个智能体或这个目录', errQuota: '额度或并发不够，起不了新对话',
    errJail: '这台机器上的云鸢还不能守住工作区边界', errTimeout: '新对话没能及时起来',
    dragHint: '按住可以拖到别处',
    focus: '这一轮请重点看', focusFold: '收起评审重点', focusUnfold: '展开评审重点', focusGo: '直接打开这一页：',
  } : {
    machine: 'Machine', port: 'Port', left: 'Left', expired: 'Expired',
    openWindow: 'Open in a separate window', popupBlocked: 'Allow pop-ups and try again', openFailed: 'Could not open the page. Please try again.',
    shot: 'Capture', reload: 'Reload', close: 'Close this debug page', closing: 'Closing…',
    keys: 'Shortcut', keysHint: 'Press the new combination', keysSaved: 'Saved', keysRecord: 'Click to change',
    shotFail: 'This browser cannot capture the page. Take a system screenshot and paste it here.',
    shotDenied: 'No picture came through. Press again and pick "This tab" in the prompt.',
    rect: 'Box', arrow: 'Arrow', text: 'Text', undo: 'Undo', done: 'Done', cancel: 'Cancel',
    typeHere: 'Say what is wrong', notes: 'Notes', noNotes: 'Nothing yet. Press the shortcut to capture.',
    del: 'Delete', pasteHint: 'You can also paste an image',
    pickHint: 'Drag to pick the area (Esc to cancel)', again: 'Re-pick',
    copied: 'Copied to clipboard', copyFail: "Couldn't copy — the image is still in the list below",
    give: 'Send to a chat', giveHint: 'It lands in the input line — you press Enter',
    noTargets: 'No running chat under this account right now',
    sending: 'Filling in…', sent: 'In the input line — go press Enter there', thisMachine: 'this machine',
    errNotFound: 'That chat is gone', errEnded: 'That chat has ended',
    errOffline: 'That machine is offline', errUpgrade: 'Kite on that machine needs an update',
    errSend: "Couldn't fill it in, please retry",
    newChat: 'Start a new one', starting: 'Starting…', offline: 'offline',
    errScope: 'That agent or folder is not granted on this machine',
    errQuota: 'Not enough quota or free slots to start a new chat',
    errJail: 'Kite on that machine cannot enforce the workspace boundary yet',
    errTimeout: "The new chat didn't come up in time",
    dragHint: 'Hold to drag me elsewhere',
    focus: 'What to check this round', focusFold: 'Collapse', focusUnfold: 'Expand', focusGo: 'Open this page: ',
  }

  // ── 快捷键 ──
  //
  // 认键按 `e.code`（物理键位）而不是 `e.key`（字符）：Alt / Shift 会改写字符，键盘布局也会——
  // 拿字符去比，同一个组合在不同机器上就是不同的键。code 与布局无关，按下 S 键永远是 KeyS。
  // 默认组合 从 Alt+Shift+S 换成 Alt+Shift+A：前者在用户的浏览器上被别人先接走了，
  // 页面根本收不到那个 keydown（2026-09-08 实测：换成 A 立刻就能唤醒）。
  var DEFAULT_HOTKEY = { alt: true, shift: true, ctrl: false, meta: false, key: 'a', code: 'KeyA' }
  var hotkey = normalizeHotkey(prefs.captureHotkey) || DEFAULT_HOTKEY

  function normalizeHotkey(h) {
    if (!h || typeof h.key !== 'string' || !h.key) return null
    return {
      alt: !!h.alt, shift: !!h.shift, ctrl: !!h.ctrl, meta: !!h.meta,
      key: String(h.key).toLowerCase(),
      // code 是后加的：老账号存下来的偏好里没有，那就还按字符认，不逼用户重设一次。
      code: typeof h.code === 'string' ? h.code : '',
    }
  }
  function hotkeyLabel(h) {
    var parts = []
    if (h.ctrl) parts.push('Ctrl')
    if (h.alt) parts.push('Alt')
    if (h.shift) parts.push('Shift')
    if (h.meta) parts.push('Meta')
    parts.push(keyLabel(h))
    return parts.join('+')
  }
  // 键名给人看：KeyA → A、Digit1 → 1，其余（F5 / Space…）用 code 原文；没有 code 才回落字符。
  function keyLabel(h) {
    var c = h.code || ''
    if (/^Key[A-Z]$/.test(c)) return c.slice(3)
    if (/^Digit[0-9]$/.test(c)) return c.slice(5)
    if (c) return c
    return h.key.length === 1 ? h.key.toUpperCase() : h.key
  }
  function matchesHotkey(e, h) {
    if (!(!!e.altKey === h.alt && !!e.shiftKey === h.shift && !!e.ctrlKey === h.ctrl && !!e.metaKey === h.meta)) {
      return false
    }
    if (h.code) return String(e.code || '') === h.code
    return String(e.key || '').toLowerCase() === h.key
  }
  function savePrefs() {
    // 存不成也不打断使用：这一轮改的东西已经生效，只是换台机器要重设。
    try {
      fetch('/__kite/prefs', {
        method: 'POST', credentials: 'same-origin',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ captureHotkey: hotkey, dock: dock }),
      }).catch(function () {})
    } catch (e) { /* 忽略 */ }
  }

  // ── 停靠位置──
  //
  // 工具条会挡住被调试页面右下角的东西，而那儿常常正是要看的按钮。位置存成**视口比例**
  // 而不是像素：在桌面上拖到左下，换手机打开时还在左下，不会跑到屏幕外面去。
  var DOT = 36
  var EDGE = 12
  var dock = normalizeDock(prefs.dock) || { rx: 1, ry: 1 } // 默认右下角

  function normalizeDock(d) {
    if (!d) return null
    var rx = Number(d.rx), ry = Number(d.ry)
    if (!isFinite(rx) || !isFinite(ry)) return null
    return { rx: clamp01(rx), ry: clamp01(ry) }
  }
  function clamp01(v) { return v < 0 ? 0 : v > 1 ? 1 : v }
  // 比例 → 像素：rx=0 贴左、rx=1 贴右，中间线性铺开，四周各留 EDGE 的余量。
  function dockPixels() {
    var maxX = Math.max(0, window.innerWidth - DOT - EDGE * 2)
    var maxY = Math.max(0, window.innerHeight - DOT - EDGE * 2)
    return { x: EDGE + maxX * dock.rx, y: EDGE + maxY * dock.ry }
  }
  function applyDock() {
    var p = dockPixels()
    host.style.left = Math.round(p.x) + 'px'
    host.style.top = Math.round(p.y) + 'px'
    syncPanelSide()
  }
  // 面板朝视口内侧展开：贴右边就往左弹、贴左边就往右弹；上下同理。
  // 判据是圆点中心落在视口的哪一半——这正是用户说的「在右侧就向左弹出，上下同理」。
  function syncPanelSide() {
    var p = dockPixels()
    var cx = p.x + DOT / 2, cy = p.y + DOT / 2
    var toLeft = cx > window.innerWidth / 2
    var toUp = cy > window.innerHeight / 2
    panel.classList.toggle('to-left', toLeft)
    panel.classList.toggle('to-right', !toLeft)
    panel.classList.toggle('to-up', toUp)
    panel.classList.toggle('to-down', !toUp)
  }

  // ── 界面 ──
  var host = document.createElement('div')
  host.style.cssText = 'position:fixed;left:0;top:0;width:36px;height:36px;z-index:2147483647;'
  var root = host.attachShadow({ mode: 'closed' })
  root.innerHTML =
    '<style>' +
    ':host{all:initial}' +
    '*{box-sizing:border-box;font:12px/1.5 -apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,"PingFang SC","Microsoft YaHei",sans-serif}' +
    '.dot{position:absolute;left:0;top:0;width:36px;height:36px;border-radius:18px;background:#1f2937;color:#fff;border:none;' +
    'cursor:grab;touch-action:none;box-shadow:0 2px 10px rgba(0,0,0,.28);display:flex;align-items:center;justify-content:center;font-weight:600}' +
    '.dot.busy{background:#b45309}' +
    '.dot.dragging{cursor:grabbing}' +
    /* 面板挂在圆点四周，靠 to-left / to-right / to-up / to-down 决定往哪边长。 */
    '.panel{position:absolute;display:none;width:264px;max-width:84vw;max-height:76vh;overflow:auto;' +
    'background:#1f2937;color:#f3f4f6;border-radius:10px;padding:10px 12px;box-shadow:0 6px 24px rgba(0,0,0,.34)}' +
    '.panel.on{display:block}' +
    '.panel.to-left{right:0}' +
    '.panel.to-right{left:0}' +
    '.panel.to-up{bottom:44px}' +
    '.panel.to-down{top:44px}' +
    /* 评审重点（智能体附的）：面板顶上的一段，可收起；每条一行，带路径的整行可点。 */
    '.focus{margin-bottom:8px;padding-bottom:8px;border-bottom:1px solid #374151}' +
    '.fhead{display:flex;align-items:center;justify-content:space-between;gap:8px;width:100%;background:none;border:none;' +
    'color:#f9fafb;font-weight:600;cursor:pointer;padding:0;text-align:left}' +
    '.fhead .chev{color:#9ca3af;transition:transform .15s}' +
    '.fhead[aria-expanded=false] .chev{transform:rotate(-90deg)}' +
    '.fl{list-style:none;margin:6px 0 0;padding:0;display:flex;flex-direction:column;gap:4px}' +
    '.fl.off{display:none}' +
    '.fi{display:grid;grid-template-columns:18px minmax(0,1fr);column-gap:8px;width:100%;text-align:left;' +
    'background:#111827;border:1px solid #374151;color:#e5e7eb;border-radius:6px;padding:5px 8px}' +
    'button.fi{cursor:pointer}' +
    'button.fi:hover{background:#0b1220;border-color:#4b5563}' +
    '.fi .n{grid-row:1 / span 2;align-self:start;width:18px;height:18px;border-radius:9px;background:#374151;color:#f9fafb;' +
    'font-size:11px;line-height:18px;text-align:center;font-weight:600}' +
    '.fi .t{overflow-wrap:anywhere}' +
    '.fi .p{grid-column:2;color:#93c5fd;font-size:11px;overflow-wrap:anywhere}' +
    '.row{display:flex;justify-content:space-between;gap:10px;padding:2px 0;color:#cbd5e1}' +
    '.row b{color:#f9fafb;font-weight:600;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}' +
    '.keyrow{margin-top:6px;padding-top:6px;border-top:1px solid #374151}' +
    '.keyrow button{background:#111827;border:1px solid #374151;color:#e5e7eb;border-radius:5px;padding:2px 8px;cursor:pointer;font-weight:600}' +
    '.keyrow button.rec{border-color:#b45309;color:#fbbf24}' +
    '.acts{display:flex;flex-wrap:wrap;gap:6px;margin-top:8px}' +
    'button.act{flex:1 1 auto;min-height:30px;padding:0 10px;border-radius:6px;border:1px solid #374151;' +
    'background:#111827;color:#e5e7eb;cursor:pointer}' +
    'button.act:hover{background:#0b1220}' +
    'button.danger{border-color:#7f1d1d;color:#fca5a5}' +
    '.notes{margin-top:8px;padding-top:6px;border-top:1px solid #374151}' +
    '.notes h4{margin:0 0 6px;font-size:11px;color:#9ca3af;font-weight:600}' +
    '.empty{color:#9ca3af;font-size:11px}' +
    '.note{display:flex;gap:8px;align-items:center;padding:4px 0}' +
    '.note img{width:44px;height:30px;object-fit:cover;border-radius:4px;border:1px solid #374151}' +
    '.note span{flex:1;min-width:0;overflow:hidden;text-overflow:ellipsis;white-space:nowrap;color:#e5e7eb}' +
    '.note button{background:none;border:none;color:#fca5a5;cursor:pointer;padding:2px 4px}' +
    '.msg{margin-top:6px;color:#fbbf24;font-size:11px}' +
    /* 「交给对话」是独立弹框：选完就关，主面板不被一长串对话列表占住。 */
    '.give-mask{position:fixed;inset:0;background:rgba(3,7,18,.6);display:none;align-items:center;justify-content:center;' +
    'z-index:2147483647;padding:16px}' +
    '.give-mask.on{display:flex}' +
    '.give-box{width:320px;max-width:92vw;max-height:80vh;overflow:auto;background:#1f2937;color:#f3f4f6;' +
    'border-radius:12px;padding:14px 16px;box-shadow:0 12px 40px rgba(0,0,0,.5)}' +
    '.give-head{display:flex;align-items:flex-start;justify-content:space-between;gap:10px}' +
    '.give-head h4{margin:0;font-size:13px;font-weight:600;color:#f9fafb}' +
    '.give-head button{background:none;border:none;color:#9ca3af;font-size:18px;line-height:1;cursor:pointer;padding:0 2px}' +
    '.give-box p{margin:2px 0 10px;font-size:11px;color:#9ca3af}' +
    '.tg{display:block;width:100%;text-align:left;background:#111827;border:1px solid #374151;color:#e5e7eb;' +
    'border-radius:6px;padding:6px 9px;margin-bottom:5px;cursor:pointer}' +
    '.tg:hover{background:#0b1220;border-color:#4b5563}' +
    '.tg b{display:block;font-weight:600;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}' +
    '.tg span{color:#9ca3af;font-size:10px}' +
    '.newrow{display:flex;gap:4px;margin-top:8px}' +
    '.newrow select{flex:1 1 auto;min-width:0;background:#111827;border:1px solid #374151;color:#e5e7eb;' +
    'border-radius:6px;padding:4px 6px}' +
    '.newrow button{background:#111827;border:1px solid #374151;color:#e5e7eb;border-radius:6px;padding:4px 10px;cursor:pointer}' +
    '.give-msg{margin-top:8px;color:#fbbf24;font-size:11px}' +
    /* 标注层 */
    '.editor{position:fixed;inset:0;background:rgba(3,7,18,.86);display:none;flex-direction:column;z-index:2147483647}' +
    '.editor.on{display:flex}' +
    '.bar{display:flex;gap:6px;padding:8px 10px;background:#111827;align-items:center;flex-wrap:wrap}' +
    '.bar button{min-height:28px;padding:0 10px;border-radius:6px;border:1px solid #374151;background:#1f2937;color:#e5e7eb;cursor:pointer}' +
    '.bar button.sel{border-color:#f59e0b;color:#fbbf24}' +
    '.bar .grow{flex:1}' +
    '.bar input{flex:2 1 220px;min-height:28px;background:#0b1220;border:1px solid #374151;border-radius:6px;color:#e5e7eb;padding:0 8px}' +
    '.stage{flex:1;display:flex;align-items:center;justify-content:center;overflow:auto;padding:10px}' +
    'canvas{max-width:100%;max-height:100%;background:#000;cursor:crosshair;box-shadow:0 8px 30px rgba(0,0,0,.5)}' +
    /* 选区层：铺满视口的截屏 + 变暗遮罩，拖出来的那块恢复原亮度（微信式） */
    '.picker{position:fixed;inset:0;display:none;z-index:2147483647;cursor:crosshair;background:#000;touch-action:none}' +
    '.picker.on{display:block}' +
    '.picker canvas{position:absolute;inset:0;width:100%;height:100%;max-width:none;max-height:none;box-shadow:none}' +
    '.tip{position:fixed;left:50%;top:24px;transform:translateX(-50%);background:rgba(17,24,39,.92);color:#e5e7eb;' +
    'padding:6px 12px;border-radius:16px;font:12px/1.4 system-ui;pointer-events:none}' +
    '</style>' +
    '<div class="panel" id="p">' +
    '<div class="focus" id="fc" style="display:none">' +
    '<button class="fhead" id="fh" aria-expanded="true"><span id="ft"></span><span class="chev" aria-hidden="true">▾</span></button>' +
    '<ol class="fl" id="fl"></ol>' +
    '</div>' +
    '<div class="row" id="mrow"><span>' + T.machine + '</span><b id="m"></b></div>' +
    '<div class="row"><span>' + T.port + '</span><b id="pt"></b></div>' +
    '<div class="row"><span id="lk">' + T.left + '</span><b id="lv"></b></div>' +
    (window.isSecureContext ? '<div class="row keyrow"><span>' + T.keys + '</span><button id="hk" title="' + T.keysRecord + '"></button></div>' : '') +
    '<div class="acts">' +
    '<button class="act" id="open-window">' + T.openWindow + '</button>' +
    (window.isSecureContext ? '<button class="act" id="s">' + T.shot + '</button>' : '') +
    '<button class="act" id="r">' + T.reload + '</button>' +
    '<button class="act danger" id="c">' + T.close + '</button>' +
    '</div>' +
    '<div class="notes"><h4>' + T.notes + '</h4><div id="nl"></div>' +
    '<button class="act" id="gopen" style="display:none;margin-top:6px;width:100%">' + T.give + '</button>' +
    '</div>' +
    '<div class="msg" id="msg"></div>' +
    '</div>' +
    '<button class="dot" id="d" aria-label="Kite" title="' + T.dragHint + '">K</button>' +
    '<div class="give-mask" id="gm">' +
    '<div class="give-box">' +
    '<div class="give-head"><h4>' + T.give + '</h4>' +
    '<button id="gclose" aria-label="' + T.cancel + '" title="' + T.cancel + '">×</button></div>' +
    '<p>' + T.giveHint + '</p>' +
    '<div id="tl"></div>' +
    '<div class="newrow" id="nw" style="display:none">' +
    '<select id="nm"></select><select id="na"></select>' +
    '<button id="nb">' + T.newChat + '</button></div>' +
    '<div class="give-msg" id="gmsg"></div>' +
    '</div>' +
    '</div>' +
    '<div class="editor" id="ed">' +
    '<div class="bar">' +
    '<button id="t-rect" class="sel">' + T.rect + '</button>' +
    '<button id="t-arrow">' + T.arrow + '</button>' +
    '<button id="t-text">' + T.text + '</button>' +
    '<button id="undo">' + T.undo + '</button>' +
    '<input id="cap" placeholder="' + T.typeHere + '" />' +
    '<button id="again">' + T.again + '</button>' +
    '<button id="keep">' + T.done + '</button>' +
    '<button id="cancel">' + T.cancel + '</button>' +
    '</div>' +
    '<div class="stage"><canvas id="cv"></canvas></div>' +
    '</div>' +
    '<div class="picker" id="pk"><canvas id="pkc"></canvas><div class="tip" id="pktip"></div></div>'

  var $ = function (id) { return root.getElementById(id) }
  var panel = $('p'), dot = $('d'), editor = $('ed'), canvas = $('cv'), msgEl = $('msg')
  var giveMask = $('gm'), giveMsgEl = $('gmsg')
  // 机器名可能查不到（机器已从机群里移除）：那就整行不显示——宁可不说，
  // 也不把 m_5f1e… 这种内部 id 摆到用户眼前。
  if (cfg.machine) $('m').textContent = cfg.machine
  else $('mrow').style.display = 'none'
  $('pt').textContent = cfg.port || ''
  if (window.isSecureContext) $('hk').textContent = hotkeyLabel(hotkey)

  // ── 评审重点 ──
  //
  // 智能体请用户看这一页时附的（cfg.reviewFocus，relay 注入；没附就没有这个键，整段不出现）。
  // 默认展开：有重点且用户没收起过这一页时，加载后面板直接打开；收起状态按「这一页」记（focusKey = 待看记录编号），
  // 存在被调试页自己的 localStorage 里——每条隧道是独立的源，不会串到别的页面。存取失败（隐私模式等）就当没记过。
  var focusItems = []
  if (cfg.reviewFocus && cfg.reviewFocus.items && cfg.reviewFocus.items.length) {
    focusItems = cfg.reviewFocus.items
  }
  var FOCUS_STORE = 'kite.debug.focusFold:' + (cfg.focusKey || '')
  function focusFolded() {
    try { return window.localStorage.getItem(FOCUS_STORE) === '1' } catch (e) { return false }
  }
  function setFocusFolded(v) {
    try {
      if (v) window.localStorage.setItem(FOCUS_STORE, '1')
      else window.localStorage.removeItem(FOCUS_STORE)
    } catch (e) { /* 记不住就算了：下次打开还是默认展开 */ }
  }
  function renderFocus() {
    var box = $('fc'), head = $('fh'), list = $('fl')
    list.textContent = ''
    box.style.display = focusItems.length ? '' : 'none'
    if (!focusItems.length) return
    $('ft').textContent = T.focus
    // 条目全用 textContent 写：这些字是智能体写的，不是可信 HTML。
    focusItems.forEach(function (it, i) {
      var li = document.createElement('li')
      var row = document.createElement(it.path ? 'button' : 'div')
      row.className = 'fi'
      var n = document.createElement('span'); n.className = 'n'; n.textContent = String(i + 1)
      var t = document.createElement('span'); t.className = 't'; t.textContent = it.text || ''
      row.appendChild(n); row.appendChild(t)
      if (it.path) {
        var p = document.createElement('span'); p.className = 'p'; p.textContent = it.path
        row.appendChild(p)
        row.title = T.focusGo + it.path
        row.addEventListener('click', function () { window.location.assign(it.path) })
      }
      li.appendChild(row)
      list.appendChild(li)
    })
    function apply(folded) {
      head.setAttribute('aria-expanded', folded ? 'false' : 'true')
      head.title = folded ? T.focusUnfold : T.focusFold
      list.classList.toggle('off', folded)
    }
    apply(focusFolded())
    head.onclick = function () {
      var next = head.getAttribute('aria-expanded') === 'true'
      setFocusFolded(next)
      apply(next)
    }
  }
  renderFocus()

  // Follow merges in this already loaded page, using its existing host-only cookie.
  // Serialize requests and stop on navigation; transient failures retain the last view.
  var focusSnapshot = JSON.stringify([cfg.focusKey || '', focusItems])
  var focusTimer, focusStopped = false, focusAbort
  function pollFocus() {
    if (focusStopped) return
    if (document.visibilityState === 'hidden') { scheduleFocus(); return }
    focusAbort = new AbortController()
    var timeout = setTimeout(function () { focusAbort.abort() }, 10000)
    fetch('/__kite/review-focus', { credentials: 'same-origin', cache: 'no-store', signal: focusAbort.signal })
      .then(function (r) {
        if (!r.ok) {
          if (r.status === 403 || r.status === 404 || r.status === 410) focusStopped = true
          throw new Error('focus unavailable')
        }
        return r.json()
      })
      .then(function (fresh) {
        if (focusStopped) return
        var items = fresh.reviewFocus && fresh.reviewFocus.items || []
        var snapshot = JSON.stringify([fresh.focusKey || '', items])
        cfg.expiresAt = fresh.expiresAt
        tick()
        if (snapshot === focusSnapshot) return
        focusSnapshot = snapshot
        focusItems = items
        FOCUS_STORE = 'kite.debug.focusFold:' + (fresh.focusKey || '')
        renderFocus()
        if (focusItems.length && !focusFolded()) {
          panel.classList.add('on')
          syncPanelSide()
        }
      })
      .catch(function () { /* retry after network failures; don't clear valid content */ })
      .finally(function () { clearTimeout(timeout); focusAbort = null; scheduleFocus() })
  }
  function scheduleFocus() {
    if (!focusStopped) focusTimer = setTimeout(pollFocus, 3000)
  }
  window.addEventListener('pagehide', function () {
    focusStopped = true
    clearTimeout(focusTimer)
    if (focusAbort) focusAbort.abort()
  })
  window.addEventListener('pageshow', function (e) {
    if (e.persisted) { focusStopped = false; scheduleFocus() }
  })
  scheduleFocus()

  function say(text) {
    msgEl.textContent = text || ''
    if (text) setTimeout(function () { if (msgEl.textContent === text) msgEl.textContent = '' }, 6000)
  }
  function sayGive(text) {
    giveMsgEl.textContent = text || ''
    if (text) setTimeout(function () { if (giveMsgEl.textContent === text) giveMsgEl.textContent = '' }, 6000)
  }

  // ── 拖动：圆点自己就是把手 ──
  //
  // 按下不算点击、松手才判定：移动超过阈值算拖，没超过算点开面板。指针捕获保证
  // 拖出圆点范围（甚至拖到 iframe 上）也不丢事件。
  var DRAG_SLOP = 4
  var dragState = null
  dot.addEventListener('pointerdown', function (e) {
    if (e.button !== undefined && e.button !== 0) return
    var p = dockPixels()
    dragState = { id: e.pointerId, sx: e.clientX, sy: e.clientY, ox: p.x, oy: p.y, moved: false }
    try { dot.setPointerCapture(e.pointerId) } catch (err) { /* 忽略 */ }
    e.preventDefault()
  })
  dot.addEventListener('pointermove', function (e) {
    if (!dragState || e.pointerId !== dragState.id) return
    var dx = e.clientX - dragState.sx, dy = e.clientY - dragState.sy
    if (!dragState.moved && Math.abs(dx) < DRAG_SLOP && Math.abs(dy) < DRAG_SLOP) return
    if (!dragState.moved) {
      dragState.moved = true
      dot.classList.add('dragging')
      panel.classList.remove('on') // 拖的时候先收起面板，否则它跟着乱飞
    }
    var maxX = Math.max(0, window.innerWidth - DOT - EDGE * 2)
    var maxY = Math.max(0, window.innerHeight - DOT - EDGE * 2)
    dock = {
      rx: maxX > 0 ? clamp01((dragState.ox + dx - EDGE) / maxX) : 0,
      ry: maxY > 0 ? clamp01((dragState.oy + dy - EDGE) / maxY) : 0,
    }
    applyDock()
  })
  function endDrag(e) {
    if (!dragState || (e && e.pointerId !== dragState.id)) return
    var moved = dragState.moved
    dragState = null
    dot.classList.remove('dragging')
    if (moved) {
      savePrefs() // 位置按账号记住，换一条调试隧道也还在那儿
      return
    }
    panel.classList.toggle('on')
    syncPanelSide()
  }
  dot.addEventListener('pointerup', endDrag)
  dot.addEventListener('pointercancel', endDrag)
  // 视口变了（转屏、开发者工具、浏览器的共享横条进出）就把圆点按比例重新摆一次。
  window.addEventListener('resize', applyDock)

  $('open-window').onclick = function () {
    // Reserve synchronously during the click, before requesting a fresh ticket.
    var target = window.open('about:blank', '_blank')
    if (!target) { say(T.popupBlocked); return }
    target.opener = null
    var button = $('open-window'); button.disabled = true
    fetch('/__kite/window-ticket', {
      method: 'POST', credentials: 'same-origin',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ path: location.pathname + location.search + location.hash }),
    }).then(function (response) {
      if (!response.ok) throw new Error('open_failed')
      return response.json()
    }).then(function (result) {
      var destination = new URL(result.enterUrl)
      if (destination.origin !== location.origin || destination.pathname !== '/__kite/enter' || target.closed) {
        throw new Error('open_failed')
      }
      target.location.replace(destination.href)
    }).catch(function () {
      target.close(); say(T.openFailed)
    }).then(function () { button.disabled = false })
  }

  $('r').onclick = function () { location.reload() }
  if (window.isSecureContext) $('s').onclick = function () { capture() }
  $('c').onclick = function () {
    var b = $('c'); b.disabled = true; b.textContent = T.closing
    fetch('/__kite/close', { method: 'POST', credentials: 'same-origin' })
      .catch(function () {})
      .then(function () { location.reload() })
  }

  // ── 快捷键设置：点一下开始录，按下的下一个组合就是新快捷键 ──
  var recording = false
  if (window.isSecureContext) $('hk').onclick = function () {
    recording = !recording
    $('hk').classList.toggle('rec', recording)
    $('hk').textContent = recording ? T.keysHint : hotkeyLabel(hotkey)
  }

  function onKeyDown(e) {
    if (recording) {
      // 单纯的修饰键不算一个组合。
      var k = String(e.key || '').toLowerCase()
      if (k === 'shift' || k === 'alt' || k === 'control' || k === 'meta') return
      e.preventDefault()
      e.stopPropagation()
      hotkey = {
        alt: !!e.altKey, shift: !!e.shiftKey, ctrl: !!e.ctrlKey, meta: !!e.metaKey,
        key: k, code: String(e.code || ''),
      }
      recording = false
      $('hk').classList.remove('rec')
      $('hk').textContent = hotkeyLabel(hotkey)
      say(T.keysSaved)
      savePrefs()
      return
    }
    if (String(e.key || '') === 'Escape') {
      if (picker.classList.contains('on')) { e.preventDefault(); closePicker(); return }
      if (editor.classList.contains('on')) { e.preventDefault(); editor.classList.remove('on'); return }
      if (giveMask.classList.contains('on')) { e.preventDefault(); closeGive(); return }
    }
    if (editor.classList.contains('on') || picker.classList.contains('on')) return // 截图流程中不再响应截图键
    if (window.isSecureContext && matchesHotkey(e, hotkey)) {
      // 只在命中时才拦——其余按键原样交给被调试的页面。
      e.preventDefault()
      capture()
    }
  }
  document.addEventListener('keydown', onKeyDown, true)

  // 粘贴一张图也能进清单（不支持网页内截图的浏览器走这条）。
  document.addEventListener('paste', function (e) {
    var items = (e.clipboardData && e.clipboardData.items) || []
    for (var i = 0; i < items.length; i++) {
      if (items[i].type && items[i].type.indexOf('image/') === 0) {
        var f = items[i].getAsFile()
        if (!f) continue
        var fr = new FileReader()
        fr.onload = function () { openEditor(String(fr.result)) }
        fr.readAsDataURL(f)
        e.preventDefault()
        return
      }
    }
  })

  // ── 截图：抓当前标签页的画面 ──
  //
  // 用屏幕捕获而不是把 DOM 重绘一遍：拿到的是**用户此刻真正看到的像素**——滚动位置、
  // 展开的弹层、canvas/WebGL 的内容都在里面。DOM 重绘那条路对复杂页面必然失真。
  //
  // 抓完一帧立刻把流停掉，不再留着复用：留着能省下每次的授权点击，代价是
  // 浏览器的「正在与 … 共享此标签页」横条会一直挂在页顶，**把被调试的页面整个往下压**——
  // 那页正是用户要验收的东西，工具条不该自己改变它的布局；而且用户在那条上按了
  // 「停止分享」之后，工具条这边还当自己在共享，两边对不上。
  var stream = null
  async function grabStream() {
    if (!navigator.mediaDevices || !navigator.mediaDevices.getDisplayMedia) return null
    stream = await navigator.mediaDevices.getDisplayMedia({
      video: { displaySurface: 'browser' },
      audio: false,
      preferCurrentTab: true,
      selfBrowserSurface: 'include',
      surfaceSwitching: 'exclude',
    })
    return stream
  }
  function stopStream() {
    if (!stream) return
    try {
      stream.getTracks().forEach(function (t) { t.stop() })
    } catch (e) { /* 忽略 */ }
    stream = null
  }

  async function capture() {
    if (editor.classList.contains('on') || picker.classList.contains('on')) return
    dot.classList.add('busy')
    // 先把工具条自己藏起来再抓：圆点和展开的面板都会被拍进去，
    // 盖住的往往正是要说的那一块。抓完（或失败）立刻恢复。
    panel.classList.remove('on')
    host.style.visibility = 'hidden'
    try {
      await nextPaint() // 等浏览器真的把它擦掉，否则抓到的还是有它的那一帧
      var s2 = await grabStream()
      if (!s2) { say(T.shotFail); return }
      var video = document.createElement('video')
      video.srcObject = s2
      video.muted = true
      await video.play()
      await new Promise(function (r) { setTimeout(r, 120) }) // 等一帧稳定
      var c = document.createElement('canvas')
      c.width = video.videoWidth
      c.height = video.videoHeight
      c.getContext('2d').drawImage(video, 0, 0)
      video.pause()
      video.srcObject = null
      stopStream() // 画面已经在手上，共享横条没有理由再占着页面
      if (!c.width || !c.height) { say(T.shotDenied); return }
      // 停掉共享后浏览器要收回那条横条、页面高度会回弹，等它落定再铺选区层，
      // 否则遮罩按旧视口铺、底下会露出一条。
      await nextPaint(60)
      openPicker(c)
    } catch (err) {
      stopStream()
      say(T.shotDenied)
    } finally {
      host.style.visibility = ''
      dot.classList.remove('busy')
    }
  }

  // 等浏览器把这一轮改动真的画上去（两帧 + 一小段，覆盖布局回弹）。
  function nextPaint(extraMs) {
    return new Promise(function (r) {
      requestAnimationFrame(function () {
        requestAnimationFrame(function () { setTimeout(r, extraMs || 0) })
      })
    })
  }

  // ── 选区：像微信截图那样先拖出范围 ──
  //
  // 抓到的是整个标签页的画面，直接拿去标注会把浏览器可视区外的东西也带上，而且往往只有一小块
  // 才是要说的问题。所以先铺一层变暗的截屏，让用户拖出那一块——拖出来的部分恢复原亮度。
  //
  // 坐标一律用**截屏自己的像素**：画布尺寸就是截屏尺寸，指针位置按画布实际显示框换算过来。
  // 这样即便截屏的宽高比与当前视口对不上（停掉共享后页面回弹就会这样），选出来的仍是那一块。
  var picker = $('pk'), pkCanvas = $('pkc'), pkTip = $('pktip')
  var shotCanvas = null, sel = null, selDrag = null

  var lastShot = null
  function openPicker(c) {
    shotCanvas = c
    lastShot = c
    sel = null
    pkCanvas.width = c.width
    pkCanvas.height = c.height
    pkTip.textContent = T.pickHint
    picker.classList.add('on')
    panel.classList.remove('on')
    drawPicker()
  }
  function closePicker() {
    picker.classList.remove('on')
    shotCanvas = null
    sel = null
    selDrag = null
  }
  // 视口像素 → 截屏像素的比例（选区阈值与描边宽度按它换算，高分屏下才不会细成一根头发）。
  function shotScale() {
    return shotCanvas && window.innerWidth ? shotCanvas.width / window.innerWidth : 1
  }
  // 指针位置 → 画布像素坐标。
  function pickerPos(e) {
    var r = pkCanvas.getBoundingClientRect()
    return {
      x: r.width ? (e.clientX - r.left) * (pkCanvas.width / r.width) : 0,
      y: r.height ? (e.clientY - r.top) * (pkCanvas.height / r.height) : 0,
    }
  }
  function drawPicker() {
    if (!shotCanvas) return
    var ctx = pkCanvas.getContext('2d')
    var w = pkCanvas.width, h = pkCanvas.height
    ctx.drawImage(shotCanvas, 0, 0)
    ctx.fillStyle = 'rgba(3,7,18,.55)'
    ctx.fillRect(0, 0, w, h)
    var r = sel || selDrag
    if (!r) return
    var x = Math.min(r.x, r.x2), y = Math.min(r.y, r.y2)
    var rw = Math.abs(r.x2 - r.x), rh = Math.abs(r.y2 - r.y)
    if (rw < 1 || rh < 1) return
    ctx.drawImage(shotCanvas, x, y, rw, rh, x, y, rw, rh)
    ctx.strokeStyle = '#f59e0b'
    ctx.lineWidth = Math.max(1, shotScale())
    ctx.strokeRect(x, y, rw, rh)
  }
  picker.addEventListener('pointerdown', function (e) {
    var p = pickerPos(e)
    selDrag = { x: p.x, y: p.y, x2: p.x, y2: p.y }
    sel = null
    picker.setPointerCapture(e.pointerId)
    drawPicker()
  })
  picker.addEventListener('pointermove', function (e) {
    if (!selDrag) return
    var p = pickerPos(e)
    selDrag.x2 = p.x
    selDrag.y2 = p.y
    drawPicker()
  })
  picker.addEventListener('pointerup', function () {
    if (!selDrag) return
    var r = selDrag
    selDrag = null
    var slop = 8 * shotScale()
    if (Math.abs(r.x2 - r.x) < slop || Math.abs(r.y2 - r.y) < slop) { drawPicker(); return } // 误点，不当选区
    sel = r
    cropToEditor()
  })

  // 把选区裁出来送进标注层。
  function cropToEditor() {
    if (!sel || !shotCanvas) return
    var x = Math.min(sel.x, sel.x2), y = Math.min(sel.y, sel.y2)
    var w = Math.abs(sel.x2 - sel.x), h = Math.abs(sel.y2 - sel.y)
    var c = document.createElement('canvas')
    c.width = Math.max(1, Math.round(w))
    c.height = Math.max(1, Math.round(h))
    c.getContext('2d').drawImage(shotCanvas, x, y, w, h, 0, 0, c.width, c.height)
    var url = c.toDataURL('image/png')
    closePicker()
    openEditor(url)
  }

  // ── 标注：方框 / 箭头 / 文字 ──
  var img = new Image()
  var shapes = []
  var tool = 'rect'
  var drag = null

  function openEditor(dataURL) {
    img = new Image()
    img.onload = function () {
      canvas.width = img.width
      canvas.height = img.height
      shapes = []
      redraw()
      editor.classList.add('on')
      panel.classList.remove('on')
      $('cap').value = ''
      setTimeout(function () { $('cap').focus() }, 30)
    }
    img.src = dataURL
  }

  function setTool(name) {
    tool = name
    ;['rect', 'arrow', 'text'].forEach(function (n) { $('t-' + n).classList.toggle('sel', n === name) })
  }
  $('t-rect').onclick = function () { setTool('rect') }
  $('t-arrow').onclick = function () { setTool('arrow') }
  $('t-text').onclick = function () {
    setTool('text')
    $('cap').focus() // 文字工具的字从这个框里取，先把焦点送过去
  }
  $('undo').onclick = function () { shapes.pop(); redraw() }
  $('cancel').onclick = function () { editor.classList.remove('on') }

  function pos(e) {
    var r = canvas.getBoundingClientRect()
    return {
      x: (e.clientX - r.left) * (canvas.width / r.width),
      y: (e.clientY - r.top) * (canvas.height / r.height),
    }
  }
  canvas.addEventListener('pointerdown', function (e) {
    var p = pos(e)
    if (tool === 'text') {
      // 用工具栏上那个输入框里的字，不弹 window.prompt——原生弹窗会冻结整页，
      // 在自动化里直接卡死，样式也完全不受控。
      var t = $('cap').value.trim()
      if (!t) { $('cap').focus(); return }
      shapes.push({ kind: 'text', x: p.x, y: p.y, text: t })
      redraw()
      return
    }
    drag = { kind: tool, x: p.x, y: p.y, x2: p.x, y2: p.y }
    canvas.setPointerCapture(e.pointerId)
  })
  canvas.addEventListener('pointermove', function (e) {
    if (!drag) return
    var p = pos(e)
    drag.x2 = p.x; drag.y2 = p.y
    redraw(drag)
  })
  canvas.addEventListener('pointerup', function () {
    if (!drag) return
    if (Math.abs(drag.x2 - drag.x) > 3 || Math.abs(drag.y2 - drag.y) > 3) shapes.push(drag)
    drag = null
    redraw()
  })

  function redraw(preview) {
    var ctx = canvas.getContext('2d')
    ctx.drawImage(img, 0, 0)
    var all = preview ? shapes.concat([preview]) : shapes
    var scale = Math.max(1, canvas.width / 900)
    ctx.lineWidth = 3 * scale
    ctx.strokeStyle = '#ef4444'
    ctx.fillStyle = '#ef4444'
    ctx.font = (16 * scale) + 'px -apple-system,"PingFang SC",sans-serif'
    all.forEach(function (s) {
      if (s.kind === 'rect') {
        ctx.strokeRect(Math.min(s.x, s.x2), Math.min(s.y, s.y2), Math.abs(s.x2 - s.x), Math.abs(s.y2 - s.y))
      } else if (s.kind === 'arrow') {
        ctx.beginPath(); ctx.moveTo(s.x, s.y); ctx.lineTo(s.x2, s.y2); ctx.stroke()
        var a = Math.atan2(s.y2 - s.y, s.x2 - s.x), h = 14 * scale
        ctx.beginPath()
        ctx.moveTo(s.x2, s.y2)
        ctx.lineTo(s.x2 - h * Math.cos(a - 0.4), s.y2 - h * Math.sin(a - 0.4))
        ctx.lineTo(s.x2 - h * Math.cos(a + 0.4), s.y2 - h * Math.sin(a + 0.4))
        ctx.closePath(); ctx.fill()
      } else if (s.kind === 'text') {
        var pad = 4 * scale, w = ctx.measureText(s.text).width
        ctx.fillStyle = 'rgba(239,68,68,.92)'
        ctx.fillRect(s.x - pad, s.y - 16 * scale, w + pad * 2, 22 * scale)
        ctx.fillStyle = '#fff'
        ctx.fillText(s.text, s.x, s.y)
        ctx.fillStyle = '#ef4444'
      }
    })
  }

  // ── 问题清单 ──
  var notes = []
  $('again').onclick = function () {
    // 重选：回到选区那一步，底图还是刚才那张，不用再抓一次（也不用再授权一次）。
    editor.classList.remove('on')
    if (lastShot) openPicker(lastShot)
  }
  $('keep').onclick = function () {
    var dataURL = canvas.toDataURL('image/png')
    notes.push({ image: dataURL, text: $('cap').value.trim() })
    editor.classList.remove('on')
    renderNotes()
    copyToClipboard(dataURL)
    openGive() // 标完就问「交给谁」——这是这条路的下一步，不该让用户自己去找
  }

  // 截完就先塞进剪贴板：很多时候用户只是想顺手贴到别处，不必非得走「交给对话」。
  function copyToClipboard(dataURL) {
    if (!window.isSecureContext) return
    try {
      if (!navigator.clipboard || !window.ClipboardItem) { say(T.copyFail); return }
      fetch(dataURL).then(function (r) { return r.blob() }).then(function (b) {
        return navigator.clipboard.write([new ClipboardItem({ 'image/png': b })])
      }).then(function () { say(T.copied) }).catch(function () { say(T.copyFail) })
    } catch (e) { say(T.copyFail) }
  }

  // ── 交给对话：填进输入行，不替用户按回车 ──
  //
  // 独立弹框而不是挂在面板里：对话列表是一长串，挂在面板里会把机器 / 端口 /
  // 按钮全挤出屏幕，而且选完之后它还赖着不走。弹框选完即关，主面板永远只有那几行。
  var targets = []
  var starters = []
  function openGive() {
    giveMask.classList.add('on')
    giveMsgEl.textContent = ''
    renderTargets()
    loadTargets()
  }
  function closeGive() {
    giveMask.classList.remove('on')
  }
  $('gclose').onclick = closeGive
  $('gopen').onclick = openGive
  giveMask.addEventListener('click', function (e) {
    if (e.target === giveMask) closeGive() // 点弹框外面关掉
  })

  function loadTargets() {
    fetch('/__kite/targets', { credentials: 'same-origin' })
      .then(function (r) { return r.ok ? r.json() : { targets: [], starters: [] } })
      .then(function (body) {
        targets = body.targets || []
        starters = body.starters || []
        renderTargets()
      })
      .catch(function () { targets = []; starters = []; renderTargets() })
  }

  // 起一个新对话：名下一个在跑的都没有时，这是唯一的出路——不该让用户为了交一张图
  // 先切回云鸢去起会话。
  function renderStarters() {
    var row = $('nw'), ms = $('nm'), as = $('na')
    if (!starters.length) { row.style.display = 'none'; return }
    row.style.display = 'flex'
    if (ms.options.length !== starters.length) {
      ms.textContent = ''
      starters.forEach(function (m, i) {
        var o = document.createElement('option')
        o.value = String(i)
        o.textContent = (m.label || m.machineId) + (m.online ? '' : ' · ' + T.offline)
        o.disabled = !m.online
        ms.appendChild(o)
      })
    }
    var cur = starters[Number(ms.value || 0)] || starters[0]
    as.textContent = ''
    ;(cur.agents || []).forEach(function (a) {
      var o = document.createElement('option')
      o.value = a
      o.textContent = a
      as.appendChild(o)
    })
  }
  $('nm').onchange = renderStarters
  $('nb').onclick = function () {
    var m = starters[Number($('nm').value || 0)]
    if (!m || !notes.length) return
    deliver({ machineId: m.machineId, agent: $('na').value, workspace: m.workspace }, $('nb'))
  }
  function renderTargets() {
    var box = $('tl')
    box.textContent = ''
    renderStarters()
    if (!targets.length) {
      var e = document.createElement('div')
      e.className = 'empty'
      e.textContent = T.noTargets
      box.appendChild(e)
      return
    }
    targets.forEach(function (t) {
      var b = document.createElement('button')
      b.className = 'tg'
      var name = document.createElement('b')
      // 机器那一段一律用名字；查不到名字就只说智能体，不退回内部 id。
      name.textContent = t.title || (t.machineLabel ? t.agent + ' · ' + t.machineLabel : t.agent)
      var sub = document.createElement('span')
      var parts = []
      if (t.machineLabel) parts.push(t.machineLabel)
      parts.push(t.agent)
      if (t.sameMachine) parts.push(T.thisMachine)
      sub.textContent = parts.join(' · ')
      b.appendChild(name); b.appendChild(sub)
      b.onclick = function () { deliver(t, b) }
      box.appendChild(b)
    })
  }
  var ERR = {
    'session.not_found': 'errNotFound', 'session.ended': 'errEnded',
    'machine.offline': 'errOffline', 'machine.upgrade_required': 'errUpgrade',
    'scope.denied': 'errScope', 'workspace.jail_required': 'errJail',
    'session.start_timeout': 'errTimeout', 'machine.upgrading': 'errUpgrade',
  }
  function deliver(target, btn) {
    if (!notes.length) return
    btn.disabled = true
    var was = btn.textContent
    btn.textContent = target.sessionId ? T.sending : T.starting
    var body = {
      text: notes.map(function (n) { return n.text }).filter(Boolean).join('\n'),
      images: notes.map(function (n) { return n.image }),
    }
    if (target.sessionId) {
      body.sessionId = target.sessionId
    } else {
      body.machineId = target.machineId
      body.agent = target.agent
      body.workspace = target.workspace
    }
    fetch('/__kite/deliver', {
      method: 'POST', credentials: 'same-origin',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body),
    }).then(function (r) {
      if (r.ok) {
        notes.length = 0
        renderNotes()
        closeGive()
        panel.classList.add('on') // 回执落在面板里，别让它跟着弹框一起消失
        syncPanelSide()
        say(T.sent)
        return
      }
      return r.json().catch(function () { return {} }).then(function (b) {
        sayGive(T[ERR[b.code]] || T.errSend)
      })
    }).catch(function () { sayGive(T.errSend) })
      .then(function () { btn.disabled = false; btn.textContent = was })
  }

  function renderNotes() {
    var box = $('nl')
    box.textContent = ''
    $('gopen').style.display = notes.length ? 'block' : 'none'
    if (!notes.length) {
      var e = document.createElement('div')
      e.className = 'empty'
      e.textContent = T.noNotes + ' ' + T.pasteHint
      box.appendChild(e)
      return
    }
    notes.forEach(function (n, i) {
      var row = document.createElement('div')
      row.className = 'note'
      var im = document.createElement('img'); im.src = n.image; row.appendChild(im)
      var sp = document.createElement('span'); sp.textContent = n.text || ('#' + (i + 1)); row.appendChild(sp)
      var del = document.createElement('button'); del.textContent = '×'; del.title = T.del
      del.onclick = function () { notes.splice(i, 1); renderNotes() }
      row.appendChild(del)
      box.appendChild(row)
    })
  }
  renderNotes()
  // 清单只活在这一页里：刷新就没了——它是「顺手记下来马上交出去」的东西，不是待办箱。
  window.__kiteDebugNotes = notes

  // 剩余时间按界面语言写全单位：中文「24 分钟」「1 小时 4 分钟」，英文「24 min」「1 h 4 min」。
  function leftText(m) {
    var h = Math.floor(m / 60), r = m % 60
    if (zh) return h > 0 ? h + ' 小时' + (r ? ' ' + r + ' 分钟' : '') : m + ' 分钟'
    return h > 0 ? h + ' h' + (r ? ' ' + r + ' min' : '') : m + ' min'
  }

  function tick() {
    var el = $('lv')
    if (!cfg.expiresAt) { el.textContent = ''; return }
    var ms = Date.parse(cfg.expiresAt) - Date.now()
    if (ms <= 0) { $('lk').textContent = ''; el.textContent = T.expired; return }
    var m = Math.floor(ms / 60000)
    el.textContent = leftText(m)
  }
  tick()
  setInterval(tick, 30000)

  ;(document.body || document.documentElement).appendChild(host)
  applyDock()
  // 有评审重点、且这一页没被收起过：面板默认就是开着的，用户一进来就看见要看什么。
  if (focusItems.length && !focusFolded()) {
    panel.classList.add('on')
    syncPanelSide()
  }
})()
