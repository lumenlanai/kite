package daemon

import (
	"context"
	"errors"
	"net"
	"strings"
)

// presignedPutError is the credential boundary for every presigned PUT failure.
// It deliberately retains no wrapped cause: net/http and provider error text may
// contain the complete signed URL, whose query string is an upload credential.
type presignedPutError struct {
	code    string
	message string
}

func (e *presignedPutError) Error() string { return e.code + ": " + e.message }

func safePresignedPutError(err error) error {
	if err == nil {
		return nil
	}
	var safe *presignedPutError
	if errors.As(err, &safe) {
		return safe
	}
	lower := strings.ToLower(err.Error())
	switch {
	case strings.Contains(lower, "requesttimetooskewed") ||
		strings.Contains(lower, "request time too skewed") ||
		strings.Contains(lower, "clock skew"):
		return &presignedPutError{
			code:    "presigned_put_clock_skew",
			message: "预签名上传因机器时钟偏差失败；请先校准系统时间后重试",
		}
	case errors.Is(err, context.DeadlineExceeded) || strings.Contains(lower, "deadline exceeded") ||
		strings.Contains(lower, "timeout") || strings.Contains(lower, "timed out"):
		return &presignedPutError{
			code:    "presigned_put_timeout",
			message: "预签名上传超时；请检查网络后重试",
		}
	case isPresignedPutDNSError(err) || strings.Contains(lower, "no such host") ||
		strings.Contains(lower, "server misbehaving"):
		return &presignedPutError{
			code:    "presigned_put_dns_failed",
			message: "预签名上传 DNS 解析失败；请检查网络或 DNS 后重试",
		}
	case strings.Contains(lower, "connection refused") || strings.Contains(lower, "no route to host") ||
		strings.Contains(lower, "network is unreachable") || strings.Contains(lower, "dial tcp") ||
		strings.Contains(lower, "connect"):
		return &presignedPutError{
			code:    "presigned_put_connection_failed",
			message: "预签名上传连接失败；请检查网络后重试",
		}
	case strings.Contains(lower, "signaturedoesnotmatch") ||
		strings.Contains(lower, "signature") ||
		strings.Contains(lower, "request has expired") ||
		strings.Contains(lower, "expiredtoken") ||
		strings.Contains(lower, "invalidaccesskey"):
		return &presignedPutError{
			code:    "presigned_put_signature_failed",
			message: "预签名上传坐标已失效；云鸢将重新获取坐标后重试",
		}
	default:
		return &presignedPutError{
			code:    "presigned_put_failed",
			message: "预签名上传失败；请稍后重试",
		}
	}
}

func isPresignedPutDNSError(err error) bool {
	var dnsErr *net.DNSError
	return errors.As(err, &dnsErr)
}
