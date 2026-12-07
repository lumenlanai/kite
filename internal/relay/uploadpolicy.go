package relay

// uploadpolicy.go ——上传类型白名单 + 大小限制（图片 blob / 语音 / 文件中转 共用）。
// 完整 AV（ClamAV / 对象存储扫描）非本 plan（design-spec scope-out）；本层做「类型闸 + 大小闸 + digest 证据」。
// digest（sha256）完整性证据由 wire 帧透传、daemon 到达即校（复用自更新验签思路），见 file_transfer.go / daemon files.go。

// UploadKind 区分三类上传的策略。
type UploadKind string

const (
	UploadImage UploadKind = "image" // composer 截图 / 粘贴图片（blob）
	UploadVoice UploadKind = "voice" // 语音录音（ /v1/asr）
	UploadFile  UploadKind = "file"  // 文件中转（工作区任意文件，沙箱在 daemon）
)
