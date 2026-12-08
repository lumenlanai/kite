package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/kit/agenttext"
)

// 设备授权落地：daemon 首启无 per-machine token 时跑这条链路——
//  1. account device flow 拿 account JWT（弹浏览器 / 机器码二选一）
//  2. 携 account JWT 调 relay POST /v1/machines/enroll 换 per-machine token + scope
//  3. token + machineId 存 keyring，重启从 keyring 取直连
//
// account base / client_id 全走 env（KITE_DAEMON_ACCOUNT_BASE_URL / KITE_DAEMON_OAUTH_CLIENT_ID），
// 禁硬编码。

const (
	// deviceFlowDeadline：device_code 授权总超时（与 account 端 expiresIn 同量级，留足人操作）。
	deviceFlowDeadline     = daemonext.DeviceFlowDeadline
	enrollCodeInvalidError = "enroll_code_invalid"
)

var errEnrollCodeRejected = errors.New(agenttext.T(agenttext.ZH, "enroll.code_invalid", nil))

// enrollResult 是 relay 入册返回。
type enrollResult struct {
	MachineID string `json:"machineId"`
	Token     string `json:"token"`
	Scope     struct {
		Agents     []string `json:"agents"`
		Workspaces []string `json:"workspaces"`
	} `json:"scope"`
}

// RunDeviceEnrollment 跑完整设备授权 + 入册，返回 per-machine token、machineId 与 account
// refresh token（供后续 401 静默续期，免再弹交互式授权）。阻塞直到授权完成 / ctx 取消 / 超时。
func RunDeviceEnrollment(ctx context.Context, cfg *Config, log *zap.Logger) (token, machineID, refreshToken string, err error) {
	host := configEnrollHost{cfg: cfg}
	for _, enroller := range daemonEnrollers(cfg, log) {
		credential, err := enroller.Acquire(ctx, host)
		if errors.Is(err, daemonext.ErrEnrollNotApplicable) {
			continue
		}
		return credential.Token, credential.MachineID, credential.RefreshToken, err
	}
	return "", "", "", daemonext.ErrEnrollNotApplicable
}

// deviceAuthFilePath 返回设备授权信息落盘路径：优先 conf 文件同目录（install 脚本知道该目录），
// 回落临时目录。
func deviceAuthFilePath() string {
	if cf := daemonConfPath(); cf != "" {
		return filepath.Join(filepath.Dir(cf), "device-auth.txt")
	}
	return filepath.Join(os.TempDir(), "kite-device-auth.txt")
}

// clearDeviceAuthFile 授权成功后删除授权提示文件（best-effort）。
func clearDeviceAuthFile() {
	_ = os.Remove(deviceAuthFilePath())
}

// cleanupEnrollmentCode removes the code after it has been used, rejected, or superseded by saved credentials.
func cleanupEnrollmentCode(log *zap.Logger) {
	path := enrollmentCodeFilePath()
	if path == "" {
		return
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		if truncateErr := os.Truncate(path, 0); truncateErr != nil {
			log.Warn("接入码文件无法清理", zap.String("path", path), zap.NamedError("remove_error", err), zap.NamedError("truncate_error", truncateErr))
			return
		}
		log.Warn("接入码文件未能删除，已清空", zap.String("path", path), zap.Error(err))
	}
}

// enrollmentCodePresent 报告接入码文件是否存在且非空。
func enrollmentCodePresent() bool {
	code, err := readEnrollmentCode(enrollmentCodeFilePath())
	defer clear(code)
	return err == nil && len(bytes.TrimSpace(code)) != 0
}

func readEnrollmentCode(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New(agenttext.T(agenttext.ZH, "enroll.code_file_invalid", nil))
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	code, err := io.ReadAll(io.LimitReader(file, 1025))
	if err != nil {
		clear(code)
		return nil, err
	}
	if len(code) > 1024 {
		clear(code)
		return nil, errEnrollCodeRejected
	}
	return code, nil
}

// enrollmentCodeFilePath follows the daemon configuration directory.
func enrollmentCodeFilePath() string {
	conf := strings.TrimSpace(os.Getenv("KITE_DAEMON_CONF_FILE"))
	if conf == "" {
		conf = defaultConfFile()
	}
	if conf == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(conf), "enroll-code")
}

func enrollCodeRejectedPath() string {
	path := enrollmentCodeFilePath()
	if path == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(path), "enroll-code-rejected")
}

func markEnrollCodeRejected() error {
	clearEnrollQuota()
	return os.WriteFile(enrollCodeRejectedPath(), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0600)
}

func clearEnrollCodeRejected() {
	_ = os.Remove(enrollCodeRejectedPath())
}

func enrollCodeRejected() bool {
	info, err := os.Stat(enrollCodeRejectedPath())
	return err == nil && info.Mode().IsRegular()
}

func enrollQuotaPath() string {
	if path := enrollmentCodeFilePath(); path != "" {
		return filepath.Join(filepath.Dir(path), "enroll-quota")
	}
	return ""
}

func markEnrollQuota(quota daemonext.EnrollQuotaError) error {
	body, err := json.Marshal(struct {
		daemonext.EnrollQuotaError
		AtMS int64 `json:"atMS"`
	}{EnrollQuotaError: quota, AtMS: time.Now().UnixMilli()})
	if err != nil {
		return err
	}
	return os.WriteFile(enrollQuotaPath(), body, 0600)
}

func readEnrollQuota() (daemonext.EnrollQuotaError, bool) {
	var quota daemonext.EnrollQuotaError
	body, err := os.ReadFile(enrollQuotaPath())
	if err != nil || json.Unmarshal(body, &quota) != nil {
		return quota, false
	}
	return quota, quota.Reason == "machine_quota_exceeded" || quota.Reason == "subscription_expired"
}

func clearEnrollQuota() {
	_ = os.Remove(enrollQuotaPath())
}

func enrollWithCode(ctx context.Context, cfg *Config, host daemonext.EnrollHost, code string) (*enrollResult, error) {
	if code == "" {
		return nil, errEnrollCodeRejected
	}
	endpoint := enrollURLFromRelay(cfg.RelayURL)
	if endpoint == "" {
		return nil, errors.New(agenttext.T(agenttext.ZH, "enroll.relay_url_invalid", nil))
	}
	body, err := json.Marshal(map[string]any{
		"code": code, "machineId": cfg.MachineID, "hostname": host.Hostname(),
		"fingerprint": host.Fingerprint(), "agents": cfg.Agents, "os": daemonext.EnrollmentOS(),
	})
	if err != nil {
		return nil, err
	}
	defer clear(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"-code", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	response, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		switch response.StatusCode {
		case http.StatusTooManyRequests:
			return nil, &enrollRateLimitError{wait: enrollmentRetryAfter(response.Header.Get("Retry-After"), time.Now())}
		case http.StatusForbidden, http.StatusGone:
			return nil, errEnrollCodeRejected
		case http.StatusPaymentRequired:
			reply, _ := io.ReadAll(io.LimitReader(response.Body, 4<<10))
			if quota := daemonext.EnrollQuotaFromResponse(response.StatusCode, reply); quota != nil {
				return nil, quota
			}
			return nil, fmt.Errorf("relay enrollment unavailable: HTTP %d", response.StatusCode)
		}
		if response.StatusCode >= 400 && response.StatusCode < 500 {
			var reply struct {
				Error string `json:"error"`
			}
			if json.NewDecoder(io.LimitReader(response.Body, 4<<10)).Decode(&reply) == nil &&
				(reply.Error == enrollCodeInvalidError || reply.Error == "code_invalid") {
				return nil, errEnrollCodeRejected
			}
		}
		return nil, fmt.Errorf("relay enrollment unavailable: HTTP %d", response.StatusCode)
	}
	var result enrollResult
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&result); err != nil {
		return nil, err
	}
	if result.Token == "" || result.MachineID == "" {
		return nil, errors.New("invalid enrollment response")
	}
	return &result, nil
}

type enrollRateLimitError struct{ wait time.Duration }

func (*enrollRateLimitError) Error() string {
	return agenttext.T(agenttext.ZH, "enroll.rate_limited", nil)
}

func enrollmentRetryAfter(header string, now time.Time) time.Duration {
	if seconds, err := strconv.ParseInt(strings.TrimSpace(header), 10, 64); err == nil &&
		seconds > 0 && seconds <= int64((1<<63-1)/time.Second) {
		return time.Duration(seconds) * time.Second
	}
	if date, err := http.ParseTime(header); err == nil && date.After(now) {
		return date.Sub(now)
	}
	// Older relays return no header. Their whole IP block lasts ten minutes.
	return 10 * time.Minute
}

func writeEnrollmentHint(log *zap.Logger, key string) {
	zh := agenttext.T(agenttext.ZH, key, nil)
	en := agenttext.T(agenttext.EN, key, nil)
	log.Warn(zh, zap.String("en", en))
	path := deviceAuthFilePath()
	err := os.MkdirAll(filepath.Dir(path), 0o700)
	if err == nil {
		err = os.WriteFile(path, []byte(zh+"\n"+en+"\n"), 0o600)
	}
	if err != nil {
		log.Warn("无法写入接入提示文件", zap.Error(err))
	}
}

// enrollURLFromRelay 把 wss://host/v1/daemon/connect 推导成 https://host/v1/machines/enroll。
func enrollURLFromRelay(relayURL string) string {
	return relayHTTPURL(relayURL, "/v1/machines/enroll")
}

// relayHTTPURL 把 wss://host/<任意路径> 推导成 https://host/<path>（ws -> http，测试桩可用）。
func relayHTTPURL(relayURL, path string) string {
	u, err := url.Parse(strings.TrimSpace(relayURL))
	if err != nil || u.Host == "" {
		return ""
	}
	scheme := "https"
	if u.Scheme == "ws" || u.Scheme == "http" {
		scheme = "http"
	}
	return scheme + "://" + u.Host + path
}
