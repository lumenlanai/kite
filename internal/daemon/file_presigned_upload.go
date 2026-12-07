package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"time"
)

// errFileChangedDuringTransfer 文件在算摘要与上传之间被改了：两次读到的字节对不上，这一趟作废、不进缓存。
var errFileChangedDuringTransfer = errors.New("file_changed_during_transfer")

// presignedUpload 描述一趟预签名直传：往哪 PUT、对象带什么头，以及 relay 签发的复用范围。
//
// 下载与在线预览（播放 / 大图 / PDF / HTML）走同一个入口，差别只在对象头。对象头跟着对象存下来，
// 所以它也进复用键——播放用的 video/mp4 + inline 对象不会被当成下载的附件对象交出去，反之亦然。
type presignedUpload struct {
	putURL          string
	ref             string // relay 为这一趟预铸的中转位
	contentType     string // 必须与 relay 签名所用一字不差
	disposition     string
	cacheScope      string // relay 签发；空 = 旧 relay，不复用
	cacheTTLSeconds int
	force           bool // 对象过期被 relay 拒收后网页重试时带上：跳过复用，一定重传
}

// uploadPresignedReusable 把 body 推到预签名位，回实际对象的 ref 与内容 SHA-256。
//
// 带复用范围时先完整读一遍算摘要，再按「范围 + 摘要 + 文件名 + 对象头」查 fileDownloads：命中就回上次的 ref，
// 那台机器不再上传；并发的同内容请求合并成一次 PUT。上传时边传边再算一遍，与先算的对不上说明文件中途被改，
// 这一趟作废且不进缓存。不带复用范围时只传一遍，边传边算。
func (l *RelayLink) uploadPresignedReusable(u presignedUpload, name string, body io.ReadSeeker, size int64) (ref, digest string, err error) {
	ttl := time.Duration(u.cacheTTLSeconds) * time.Second
	if u.cacheScope == "" || ttl <= 0 || ttl > time.Hour {
		sent := sha256.New()
		if err := l.httpPutStream(u.putURL, u.contentType, u.disposition, io.TeeReader(body, sent), size); err != nil {
			return "", "", err
		}
		return u.ref, hex.EncodeToString(sent.Sum(nil)), nil
	}
	sum := sha256.New()
	if n, err := io.Copy(sum, io.LimitReader(body, size+1)); err != nil || n != size {
		return "", "", errFileChangedDuringTransfer
	}
	digest = hex.EncodeToString(sum.Sum(nil))
	key := strings.Join([]string{u.cacheScope, digest, name, u.contentType, u.disposition}, "\x00")
	ref, err = l.fileDownloads.upload(key, u.force, ttl, func() (string, error) {
		if _, err := body.Seek(0, io.SeekStart); err != nil {
			return "", err
		}
		sent := sha256.New()
		if err := l.httpPutStream(u.putURL, u.contentType, u.disposition, io.TeeReader(body, sent), size); err != nil {
			return "", err
		}
		if hex.EncodeToString(sent.Sum(nil)) != digest {
			return "", errFileChangedDuringTransfer
		}
		return u.ref, nil
	})
	if err != nil {
		return "", "", err
	}
	return ref, digest, nil
}

// presignedUploadError 把上传失败写成回给网页的错误：文件中途被改回固定的码（网页按码出文案），其余带前缀照实说。
func presignedUploadError(prefix string, err error) string {
	switch err.Error() {
	case "file_transfer_unavailable", "file_transfer_too_large", "file_download_unavailable":
		return err.Error()
	}
	if errors.Is(err, errFileChangedDuringTransfer) {
		return errFileChangedDuringTransfer.Error()
	}
	if errors.Is(err, errSecretUploadBlocked) {
		return errSecretUploadBlocked.Error()
	}
	return prefix + err.Error()
}
