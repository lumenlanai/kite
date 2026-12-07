package daemon

// volumesFn / fixedVolumesFn 是盘符枚举的注入点：生产恒为平台实现（Windows 真枚举、Unix 恒 nil），
// 单测替换成可控假盘符表。
//
// 🔴 有注入点才验得动。这两处在 Linux 上都返回 nil，直接调平台函数写出来的断言在 CI 上是
// nil == nil——删掉产品代码里那一行赋值也照样绿。
var (
	volumesFn      = listVolumes
	fixedVolumesFn = listFixedVolumes
)
