package daemon

// deliveryTestScreen 给真机联调用：这一屏的输入框是不是空的、可以直接送（ready）。
// 「忙不忙」不再读屏，取自原生记录；事务只看输入框。
func deliveryTestScreen(vendor string, raw []byte) string {
	if box, ok := tuiInputBox(vendor, raw); ok {
		if box != "" {
			return "draft"
		}
		return "ready"
	}
	return "unknown_screen"
}
