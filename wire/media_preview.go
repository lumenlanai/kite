package wire

import "strings"

// 媒体（视频 / 音频）在线播放的共享判定表 —— relay 与 daemon 的**单一来源**。
//
// 为什么要单独抽一张表、而不是继续留在 daemon 的 filePreviewKind 里：媒体这条路与 image/pdf/html
// 那三类的取字节方式不同。那三类是「把整个文件取成字节再渲染」，网页 fetch 成 blob 就行，对象存到
// OSS 上的 Content-Type 是什么无所谓；媒体要的是**边下边播 + 拖进度条**，网页把地址直接交给
// <video>/<audio>，由浏览器自己发 Range 请求——这时对象自身的 Content-Type 就是硬门槛：
// application/octet-stream 的 mp4 在 Safari / Firefox 上一律不起播。
//
// 而 OSS 预签名 PUT 把 Content-Type 计进签名串：relay 铸位时用什么，daemon 上传时就必须用什么，
// Content-Type 与签名不一致会返回 SignatureDoesNotMatch(403)。因此两端必须共用
// 扩展名到 MIME 类型的映射，保证 daemon 按 relay 签名时所用的值上传。
//
// 判据都在这张表里，逻辑不分家：新增一种媒体格式只加一行，不改任何分支。

// MaxMediaPreviewBytes 媒体在线播放的中转上限（512MB）。
//
// 比普通富预览的 50MB 放宽，是因为媒体的常见体量本就在那之上；但仍要有个头——每次点开都要由
// 远程机器把整份字节推一趟对象存储，无限大意味着用户在网页上按一下就让自己的家用上行跑满几十分钟。
// 超过这道界如实提示下载（红线 G1：不谎称、不静默截断）。
const MaxMediaPreviewBytes = 512 << 20

// mediaPreviewMIMEByExt 后缀 → (kind, MIME)。只收**浏览器原生 <video>/<audio> 真能解**的容器：
// 装不出来的格式（mkv/avi/flv/wmv…）不进表，留给下载路径，免得网页上给个播放器却是黑屏。
var mediaPreviewMIMEByExt = map[string][2]string{
	// 视频
	"mp4":  {FilePreviewKindVideo, "video/mp4"},
	"m4v":  {FilePreviewKindVideo, "video/mp4"},
	"mov":  {FilePreviewKindVideo, "video/quicktime"}, // Safari 原生；Chrome 多数 H.264 mov 也可解
	"webm": {FilePreviewKindVideo, "video/webm"},
	"ogv":  {FilePreviewKindVideo, "video/ogg"},
	// 音频
	"mp3":  {FilePreviewKindAudio, "audio/mpeg"},
	"m4a":  {FilePreviewKindAudio, "audio/mp4"},
	"aac":  {FilePreviewKindAudio, "audio/aac"},
	"wav":  {FilePreviewKindAudio, "audio/wav"},
	"flac": {FilePreviewKindAudio, "audio/flac"},
	"ogg":  {FilePreviewKindAudio, "audio/ogg"},
	"oga":  {FilePreviewKindAudio, "audio/ogg"},
	"opus": {FilePreviewKindAudio, "audio/ogg"},
}

// MediaPreviewMIME 按文件名（或相对路径）后缀判媒体类型：命中回 (video|audio, MIME)，未命中回两个空串。
//
// 只看最后一个 '.' 之后的部分，且同时兼容 '/' 与 '\\' 两种分隔符——relay 侧拿到的是网页传来的
// RelPath（可能是 Windows 机器上的反斜杠路径），daemon 侧拿到的是 filepath.Base 后的文件名。
func MediaPreviewMIME(name string) (kind, mime string) {
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	dot := strings.LastIndex(name, ".")
	if dot < 0 || dot == len(name)-1 {
		return "", ""
	}
	if v, ok := mediaPreviewMIMEByExt[strings.ToLower(name[dot+1:])]; ok {
		return v[0], v[1]
	}
	return "", ""
}

// IsMediaPreviewKind 判某个富预览分类是否走「直链边下边播」那条路（区别于 image/pdf/html 的取字节渲染）。
func IsMediaPreviewKind(kind string) bool {
	return kind == FilePreviewKindVideo || kind == FilePreviewKindAudio
}
