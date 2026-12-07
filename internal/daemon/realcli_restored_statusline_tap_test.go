package daemon

// 真机用例整批找回：readContextUsageFile 原在生产 statusline_tap.go，11-03 作为只靠测试续命的代码删除；
// 现只有真机门读状态栏输出时用，放回测试侧，不回生产。

func readContextUsageFile(path string) (used, window int64, ok bool) {
	value, valid := readStatuslineUsageFile(path)
	return value.Used, value.Window, valid && value.Window > 0 && value.Used >= 0
}
