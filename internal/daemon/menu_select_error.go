package daemon

import "errors"

// menuSelectError 带原因码的点选失败：SelectMenu 的调用方（网页回执、MCP）据码回报，不靠解析报错文字。
type menuSelectError struct {
	code string
	msg  string
}

func (e *menuSelectError) Error() string { return e.msg }

// menuSelectCode 取点选失败的原因码；认不出的按写入失败算（一定是按键这一步出了问题）。
func menuSelectCode(err error) string {
	var e *menuSelectError
	if errors.As(err, &e) {
		return e.code
	}
	return "write_failed"
}
