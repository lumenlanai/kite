package daemon

import (
	"errors"
	"io"
	"mime"
	"path/filepath"
	"strings"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/secretguard"
)

// secret_upload.go —— 密钥交付出口 ⑤ 在文件上行上的补法（E3）。
//
// 文本先遮后传；二进制命中就拒绝上传并给一句人话。附件、跨机文件、存储上传与文件预览
// 走同一套判断。识别不了类型（例如 application/octet-stream）时按二进制处理：宁可拒收，
// 不把可能带值的字节发出去。

// errSecretUploadBlocked 是二进制文件里出现已交付密钥时的拒绝文案（给用户看，不出现内部名词）。
var errSecretUploadBlocked = errors.New(agenttext.T(agenttext.ZH, "secret.upload.blocked", nil))

// maxSecretMaskUploadBytes 是「先完整读进内存再遮」的文本上限；更大的文本改走边传边扫，
// 命中即中止（不为了遮一个超大文件把内存打满）。
const maxSecretMaskUploadBytes = 64 << 20

// isTextUpload 按 Content-Type 与文件名判这段字节是不是文本（文本可以遮，二进制只能拒）。
func isTextUpload(contentType, name string) bool {
	ct := strings.ToLower(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0]))
	if strings.HasPrefix(ct, "text/") {
		return true
	}
	switch ct {
	case "application/json", "application/xml", "application/x-yaml", "application/yaml",
		"application/javascript", "application/x-sh", "application/sql":
		return true
	}
	if strings.HasSuffix(ct, "+json") || strings.HasSuffix(ct, "+xml") {
		return true
	}
	if ct == "" || ct == "application/octet-stream" {
		if ext := strings.ToLower(filepath.Ext(name)); ext != "" {
			if mt := mime.TypeByExtension(ext); mt != "" {
				return isTextUpload(mt, "")
			}
		}
	}
	return false
}

// secretUploadBytes 处理一段完整的上传字节：命中已交付值时，文本先遮后传，二进制拒绝。
// name 只用于判类型，可以是空串。
func secretUploadBytes(data []byte, contentType, name, exit string) ([]byte, error) {
	g := secretEgressGuard()
	if !g.Active() || len(data) == 0 {
		return data, nil
	}
	if _, hits := g.TextIn(secretguard.AllSessions, data); hits == 0 {
		return data, nil
	}
	if !isTextUpload(contentType, name) {
		return nil, errSecretUploadBlocked
	}
	return secretEgressText(secretguard.AllSessions, data, exit), nil
}

// secretUploadBlocked 只做检测（二进制没有可遮的表示，命中就拒）。
func secretUploadBlocked(data []byte, contentType, name string) bool {
	if !secretEgressActive() || len(data) == 0 {
		return false
	}
	_, err := secretUploadBytes(data, contentType, name, secretExitUpload)
	return errors.Is(err, errSecretUploadBlocked)
}

// secretScanReader 是边传边扫的读取器（二进制 / 超大文本）：命中已交付值就让读取失败，
// 上传随之中止。carry 保留 overlap 字节，值跨在两次 Read 之间也认得出。
type secretScanReader struct {
	r     io.ReadSeeker
	guard *secretguard.Guard
	carry []byte
	over  int
}

func newSecretScanReader(r io.ReadSeeker) *secretScanReader {
	over := secretguard.MaxExactValueLen
	if over < 8192 {
		over = 8192 // wire.SecretMaxValueBytes：值最长 8 KB
	}
	s := &secretScanReader{r: r, guard: secretEgressGuard(), over: over - 1}
	return s
}

func (s *secretScanReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if n > 0 && s.guard != nil && s.guard.Active() {
		buf := p[:n]
		if len(s.carry) > 0 {
			joined := make([]byte, 0, len(s.carry)+n)
			joined = append(joined, s.carry...)
			joined = append(joined, buf...)
			buf = joined
		}
		if _, hits := s.guard.TextIn(secretguard.AllSessions, buf); hits > 0 {
			s.carry = nil
			return 0, errSecretUploadBlocked
		}
		if len(buf) > s.over {
			s.carry = append(s.carry[:0], buf[len(buf)-s.over:]...)
		} else {
			s.carry = append(s.carry[:0], buf...)
		}
	}
	return n, err
}

// Seek 让 uploadPresignedReusable 的「先算摘要、再重放上传」继续可用：回到开头时丢掉续接字节。
func (s *secretScanReader) Seek(offset int64, whence int) (int64, error) {
	pos, err := s.r.Seek(offset, whence)
	if err == nil && pos == 0 {
		s.carry = nil
	}
	return pos, err
}
