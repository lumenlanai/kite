// Package shared 放网页与 Go 共用的文件：一份字节，两种消费方。
// 网页经相对路径 import，Go 经本包的 embed 读取。
package shared

import _ "embed"

//go:embed machine-restart-commands.json
var MachineRestartCommands []byte

//go:embed kite-mark.svg
var KiteMark []byte
