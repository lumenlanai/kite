package daemon

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"slices"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/kit/agenttext"
)

func (daemonPluginHost) DefaultEdition() string { return string(defaultEdition) }

func (daemonPluginHost) Env(key, fallback string) string { return env(key, fallback) }

func (daemonPluginHost) SplitCSV(value string) []string { return splitCSV(value) }

func (h daemonPluginHost) WithContainerFilesLock(fn func()) bool {
	lock := h.ContainerFiles()
	if lock == nil {
		return false
	}
	lock.Lock()
	defer lock.Unlock()
	fn()
	return true
}

func (daemonPluginHost) NewSysCmd(ctx context.Context, name string, args ...string) *exec.Cmd {
	return newSysCmd(ctx, name, args...)
}

func (configEnrollHost) ClearDeviceAuthFile() { clearDeviceAuthFile() }

func (configEnrollHost) DeviceAuthFilePath() string { return deviceAuthFilePath() }

func (configEnrollHost) EnrollURLFromRelay(relayURL string) string {
	return enrollURLFromRelay(relayURL)
}

func (configEnrollHost) JWTSubject(token string) string { return jwtSubject(token) }

func (configEnrollHost) RelayHTTPURL(relayURL, path string) string {
	return relayHTTPURL(relayURL, path)
}

func (configEnrollHost) ResetPending() bool { return resetPending() }

func (configEnrollHost) WriteIdentityRetired() error { return writeIdentityRetired() }

func (configEnrollHost) OpenURL(url string) error { return openURL(url) }

func (h configEnrollHost) Enrollment() daemonext.AccountEnrollmentConfig {
	settings := h.cfg.enrollment
	return daemonext.AccountEnrollmentConfig{
		AccountBaseURL: settings.AccountBaseURL, OAuthClientID: settings.OAuthClientID,
		OAuthScopes: slices.Clone(settings.OAuthScopes), AuthOrigins: slices.Clone(settings.AuthOrigins),
	}
}

func (configEnrollHost) NewAccountClient(baseURL, clientID, product string) daemonext.AccountClient {
	return NewAccountClient(baseURL, clientID, product)
}

func (configEnrollHost) NewKeyringStore(cfg *daemonext.Config) daemonext.KeyringStore {
	if cfg == nil {
		return hostEnrollmentKeyring{newKeyringStore(nil)}
	}
	return hostEnrollmentKeyring{newKeyringStore(&Config{RelayURL: cfg.RelayURL})}
}

type hostEnrollmentKeyring struct{ keyringStore }

func (h hostEnrollmentKeyring) SaveOwnerSub(sub string) error {
	return h.keyringStore.saveOwnerSub(sub)
}

func (h daemonPluginHost) BridgeCommand(args []string, stdout, stderr io.Writer) int {
	edition := configuredDaemonEdition()
	if h.l == nil {
		edition = daemonCommandEdition()
	}
	if run := edition.commands()["app-mcp-stdio"]; run != nil {
		return run(args, stdout, stderr)
	}
	fmt.Fprintln(stderr, edition.unsupportedAppMCP(agenttext.ZH))
	return 2
}
