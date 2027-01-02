# 云鸢（Kite）v0.57.0 发版说明

## 主要变化

1. **插件列表和添加连接打开更快**，安装前就能先看清插件的内容。
2. **插件有变化时会让你重看一遍**，确认后再安装。
3. **「运维」里一家服务读得慢，不再拖住其他几家。**
4. **「运维」能查看其他地域的资源**（需要「运维」1.2.0 或更新版本）。
5. **应用与插件的修复**
   - 应用依赖的内容不可用、而新版本需要更新云鸢时，会直接告诉你需要哪个版本。
   - 安装前列出的依赖版本，和实际装上的一致。
   - 应用在后台装好或卸载后，「设置 → 应用」的列表和数量当场更新，你的搜索、页签和打开的弹框保持不变。
6. **测试站升级后应用正常换到新版本**：用 `kite-testenv-pull` 跨版本升级时生效。

---

# Kite v0.57.0 release notes

## What's new

1. **The plugin list and Add connection open faster**, and you can look through a plugin before installing it.
2. **If a plugin has changed, you're asked to review it again** before it installs.
3. **In Ops, one slow service no longer holds up the others.**
4. **Ops can show resources in other regions** (requires Ops 1.2.0 or later).
5. **Fixes for apps and plugins**
   - When something an app depends on is unavailable and the newer version needs a newer Kite, you're told which version you need.
   - The dependency versions listed before installing match what actually gets installed.
   - When an app finishes installing or is removed in the background, the list and counts in Settings → Apps update right away. Your search, tab and open dialogs stay as they are.
6. **Apps switch to their new versions after a test site upgrade** when you upgrade across versions with `kite-testenv-pull`.
