//go:build !windows

package daemon

import "github.com/pkg/browser"

// openURL 在默认浏览器打开 url（非 Windows：直接用 pkg/browser → xdg-open / open，无控制台窗口问题）。
func openURL(url string) error {
	return browser.OpenURL(url)
}
