package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mattn/go-isatty"

	"github.com/lumenlanai/kite/kit/agenttext"
)

func resetPendingPath() string {
	return filepath.Join(filepath.Dir(daemonConfPath()), "identity-reset-pending")
}
func resetPending() bool { _, err := os.Stat(resetPendingPath()); return err == nil }
func setResetPending() error {
	p := resetPendingPath()
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		return err
	}
	return os.WriteFile(p, []byte("pending\n"), 0600)
}

// localIdentity is the same credential candidate for status and daemon startup.
func localIdentity(cfg *Config, store keyringStore, codeFirst bool) (token, id string, err error) {
	if resetPending() {
		return "", "", nil
	}
	id = cfg.MachineID
	if id == "" {
		id, _ = store.LoadMachineID()
	}
	if codeFirst {
		return "", id, nil
	}
	token = cfg.Token
	if token == "" {
		token, err = store.LoadToken()
		if errors.Is(err, errKeyringEmpty) {
			err = nil
		}
	}
	return token, id, err
}

func removedIdentity(id string) bool {
	return removedMarkerExists() && (id == "" || removedMarkerMatches(id))
}

func statusIdentity(cfg *Config) (bool, string, error) {
	return installationIdentity(context.Background(), cfg, false)
}

// errIdentityUnverifiable means the relay could not answer whether the local
// credential is still valid. It is not a rejection: keep the credential.
var errIdentityUnverifiable = errors.New("relay identity: verification unavailable")

func installationIdentity(ctx context.Context, cfg *Config, verifyRelay bool) (bool, string, error) {
	if identityRetired() || resetPending() {
		return false, "", nil
	}
	token, id, err := localIdentity(cfg, newKeyringStore(cfg), cfg.ContainerMode && enrollmentCodePresent())
	if removedIdentity(id) || err != nil || token == "" {
		return false, id, err
	}
	if verifyRelay {
		accepted, verifyErr := relayAcceptsIdentity(ctx, cfg, token, id)
		if verifyErr != nil {
			return false, id, verifyErr
		}
		if !accepted {
			return false, id, nil
		}
	}
	return true, id, nil
}

// relayAcceptsIdentity returns false only when the relay explicitly rejects the
// credential. Network failures, timeouts, 5xx and other inconclusive answers
// return an error so callers keep the credential instead of discarding it.
func relayAcceptsIdentity(ctx context.Context, cfg *Config, token, id string) (bool, error) {
	candidate := *cfg
	candidate.Token = token
	candidate.MachineID = id
	if id == "" {
		candidate.MachineID = cfg.Hostname
	}
	verifyCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err := fetchRelayOwner(verifyCtx, &candidate)
	if err == nil {
		return true, nil
	}
	var httpErr *relayIdentityHTTPError
	if errors.As(err, &httpErr) {
		switch httpErr.Status {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusGone:
			return false, nil
		}
	}
	return false, fmt.Errorf("%w: %v", errIdentityUnverifiable, err)
}

func runIdentityStatus(args []string) int {
	verifyRelay := len(args) == 2 && args[0] == "--json" && args[1] == "--verify-relay"
	if len(args) != 0 && !(len(args) == 1 && args[0] == "--json") && !verifyRelay {
		fmt.Fprintln(os.Stderr, agenttext.T(agenttext.ZH, "enroll.status_usage", nil))
		return 2
	}
	cfg, err := LoadConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, "读取接入状态失败:", err)
		return 1
	}
	enrolled, id, err := installationIdentity(context.Background(), cfg, verifyRelay)
	if err != nil {
		if errors.Is(err, errIdentityUnverifiable) {
			// The credential is kept: the installer must not replace a possibly
			// healthy enrollment just because the relay could not answer.
			fmt.Fprintln(os.Stderr, agenttext.T(agenttext.ZH, "enroll.verify_unavailable", nil))
			return 3
		}
		if errors.Is(err, errKeyringLocked) {
			fmt.Fprintln(os.Stderr, agenttext.T(agenttext.ZH, "install.keyring_locked", agenttext.P{"conf": daemonConfPath()}))
		} else {
			fmt.Fprintln(os.Stderr, "无法读取接入状态，请检查本机凭据存储。")
		}
		return 1
	}
	var enrollProblem string
	type enrollLimit struct {
		Max     int `json:"max"`
		Current int `json:"current"`
	}
	var limit *enrollLimit
	if !enrolled {
		quota, quotaFull := readEnrollQuota()
		switch {
		case removedIdentity(id):
			enrollProblem = "removed"
		case enrollCodeRejected():
			enrollProblem = "code_rejected"
		case quotaFull:
			enrollProblem = quota.Reason
			limit = &enrollLimit{Max: quota.Max, Current: quota.Current}
		case cfg.enrollment.AccountBaseURL == "" && !enrollmentCodePresent():
			enrollProblem = "awaiting_code"
		}
	}
	if len(args) == 0 {
		if identityRetired() {
			fmt.Println(errIdentityRetired.Error())
		} else if enrolled {
			fmt.Println("这台电脑已经接入云鸢。这次只更新程序，保留接入，不需要重新授权。")
		} else if enrollProblem == "removed" {
			fmt.Println(agenttext.T(agenttext.ZH, "enroll.removed_hint", nil))
		} else if enrollProblem == "code_rejected" {
			fmt.Println(agenttext.T(agenttext.ZH, "enroll.code_rejected_status", nil))
		} else if limit != nil {
			fmt.Println(agenttext.T(agenttext.ZH, "enroll.quota_full_status", nil))
		} else if enrollProblem == "awaiting_code" {
			fmt.Println(agenttext.T(agenttext.ZH, "enroll.awaiting_code", nil))
		} else {
			fmt.Println("这台电脑尚未接入。")
		}
		return 0
	}
	if err := json.NewEncoder(os.Stdout).Encode(struct {
		Enrolled      bool         `json:"enrolled"`
		MachineID     string       `json:"machineId"`
		EnrollProblem string       `json:"enrollProblem,omitempty"`
		EnrollLimit   *enrollLimit `json:"enrollLimit,omitempty"`
	}{enrolled, id, enrollProblem, limit}); err != nil {
		return 1
	}
	return 0
}
func clearCredentialsForEnrollment(store keyringStore) error {
	if err := store.Clear(); err != nil {
		return err
	}
	for _, load := range []func() (string, error){store.LoadToken, store.LoadRefreshToken} {
		value, err := load()
		if value != "" || err != nil && !errors.Is(err, errKeyringEmpty) {
			return errors.New(agenttext.T(agenttext.ZH, "enroll.credentials_clear_failed", nil))
		}
	}
	return nil
}

func confirmReset(yes bool, tty bool, input io.Reader, output io.Writer) error {
	if !tty {
		if !yes {
			return errors.New("非交互重置需要 --reset --yes")
		}
		return nil
	}
	fmt.Fprint(output, "将以新的身份重新接入：这台电脑上的对话会结束，原来的设置和授权不会带过来，需要在网页上重新授权。输入 yes 继续：")
	line, err := bufio.NewReader(input).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if strings.TrimSpace(line) != "yes" {
		return errors.New("未确认重置")
	}
	return nil
}
func terminalInput() bool {
	return isatty.IsTerminal(os.Stdin.Fd()) || isatty.IsCygwinTerminal(os.Stdin.Fd())
}
func retireIdentity(ctx context.Context, cfg *Config, token string) error {
	endpoint := enrollURLFromRelay(cfg.RelayURL)
	if endpoint == "" || token == "" {
		return errors.New("无法联系原记录")
	}
	endpoint = strings.TrimSuffix(endpoint, "/v1/machines/enroll") + "/v1/daemon/identity/retire"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("停用请求返回 %d", resp.StatusCode)
	}
	return nil
}
func resetIdentity(ctx context.Context, cfg *Config, stop func() error, output io.Writer) error {
	// An externally supplied token would override the new identity on the next start.
	if cfg.Token != "" || cfg.MachineID != "" {
		return errors.New("请先移除手动配置的接入信息，再重置")
	}
	if err := stop(); err != nil {
		return fmt.Errorf("停止服务失败: %w", err)
	}
	store := newKeyringStore(cfg)
	token, _ := store.LoadToken()
	if err := retireIdentity(ctx, cfg, token); err != nil {
		fmt.Fprintln(output, "原来的那条记录稍后可以在设备页移除。")
	}
	if err := setResetPending(); err != nil {
		return err
	}
	resetCredentialsForReinstall(cfg)
	if err := clearRemovedMarker(); err != nil {
		return err
	}
	for _, load := range []func() (string, error){store.LoadToken, store.LoadMachineID, store.LoadRefreshToken} {
		value, err := load()
		if err == nil && value != "" {
			return errors.New("无法清除原来的接入信息")
		}
		if err != nil && !errors.Is(err, errKeyringEmpty) {
			return fmt.Errorf("无法确认接入信息已清除: %w", err)
		}
	}
	if err := os.Remove(identityRetiredPath()); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
