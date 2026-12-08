package daemon

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/lib/deployprofile"
)

var updateChannel daemonext.UpdateChannel
var deployment deployprofile.Daemon

func daemonUpdateChannel() daemonext.UpdateChannel { return updateChannel }

// Deployment returns the daemon settings supplied by the build.
func Deployment() deployprofile.Daemon {
	cfg := deployment
	cfg.TrustedMCPHostSuffixes = slices.Clone(cfg.TrustedMCPHostSuffixes)
	return cfg
}

type configEnrollHost struct{ cfg *Config }

func (h configEnrollHost) Hostname() string    { return h.cfg.Hostname }
func (h configEnrollHost) Fingerprint() string { return h.cfg.Fingerprint }
func (h configEnrollHost) MachineID() string   { return h.cfg.MachineID }
func (h configEnrollHost) RelayURL() string    { return h.cfg.RelayURL }
func (h configEnrollHost) Agents() []string    { return slices.Clone(h.cfg.Agents) }

// daemonEdition names one composition registered in this binary.
type daemonEdition string

const daemonEditionEnv = "KITE_DAEMON_EDITION"
const editionSolo daemonEdition = "solo"

var defaultEdition = editionSolo
var soloComposition = Composition{
	Name:           string(editionSolo),
	Plugins:        func(daemonext.DaemonHost) []daemonext.DaemonPlugin { return []daemonext.DaemonPlugin{} },
	OwnerFromRelay: true,
}
var compositions = map[daemonEdition]Composition{editionSolo: soloComposition}

// ApplyOptions validates the composition and selects the default edition.
func ApplyOptions(opts Options) error {
	profile := opts.Profile
	if !reflect.DeepEqual(profile, deployprofile.Profile{}) {
		if err := profile.Validate(); err != nil {
			return err
		}
	}
	settings := profile.Daemon
	settings.TrustedMCPHostSuffixes = slices.Clone(settings.TrustedMCPHostSuffixes)
	channel := daemonext.UpdateChannel{
		ReleaseBase: settings.ReleaseBase, RuntimeMirror: settings.RuntimeMirrorBase,
	}
	if settings.ReleasePublicKey != "" {
		key, err := base64.StdEncoding.DecodeString(settings.ReleasePublicKey)
		if err != nil {
			return fmt.Errorf("daemon: release public key: %w", err)
		}
		channel.PublicKeys = []ed25519.PublicKey{ed25519.PublicKey(key)}
	}
	table := map[daemonEdition]Composition{editionSolo: soloComposition}
	for _, composition := range opts.Compositions {
		name := daemonEdition(composition.Name)
		switch {
		case name == "":
			return errors.New("daemon: composition name is empty")
		case name == editionSolo:
			return errors.New(`daemon: composition "solo" is built in`)
		case table[name].Name != "":
			return fmt.Errorf("duplicate daemon composition: %s", name)
		case composition.Plugins == nil:
			return fmt.Errorf("daemon: composition %s has no Plugins", name)
		}
		table[name] = composition
	}
	selected := daemonEdition(opts.DefaultEdition)
	if selected == "" {
		selected = editionSolo
	}
	if _, registered := table[selected]; !registered {
		return fmt.Errorf("daemon: default edition %s is not registered", selected)
	}
	compositions, defaultEdition = table, selected
	updateChannel = channel
	deployment = settings
	return nil
}

func ConfigureAccountEnrollment(cfg *Config) {
	if load := compositions[configuredDaemonEdition()].Enrollment.LoadConfig; load != nil {
		cfg.enrollment = load(env)
	}
}

func ownerFromRelay() bool {
	return compositions[configuredDaemonEdition()].OwnerFromRelay
}

func daemonEnrollers(cfg *Config, log *zap.Logger) []daemonext.Enroller {
	enrollers := []daemonext.Enroller{codeEnroller{cfg: cfg, log: log}}
	if enroller := compositions[configuredDaemonEdition()].Enrollment.NewEnroller; enroller != nil {
		enrollers = append(enrollers, enroller(configEnrollHost{cfg: cfg}, log))
	}
	return enrollers
}

func enrollmentRefresh(cfg *Config, store keyringStore, log *zap.Logger) silentReauthFunc {
	reauth := compositions[configuredDaemonEdition()].Enrollment.SilentReauth
	if reauth == nil {
		return nil
	}
	return reauth(configEnrollHost{cfg: cfg}, hostEnrollmentKeyring{store}, log)
}

func daemonPlugins(l *RelayLink) []daemonext.DaemonPlugin {
	return editionPlugins(l, configuredDaemonEdition())
}

func configuredDaemonEdition() daemonEdition {
	return parseDaemonEdition(os.Getenv("KITE_DAEMON_EDITION"))
}

func parseDaemonEdition(value string) daemonEdition {
	edition := daemonEdition(value)
	if _, registered := compositions[edition]; registered {
		return edition
	}
	return defaultEdition
}

// Short commands run before LoadConfig reads the installer's daemon.env.
func daemonCommandEdition() daemonEdition {
	if value, ok := os.LookupEnv("KITE_DAEMON_EDITION"); ok {
		return parseDaemonEdition(value)
	}
	for key, value := range daemonEnvFile(daemonConfPath()) {
		if key == daemonEditionEnv {
			return parseDaemonEdition(value)
		}
	}
	return defaultEdition
}

func (edition daemonEdition) unsupportedAppMCP(locale agenttext.Locale) string {
	p := agenttext.P{"command": "app-mcp-stdio"}
	if text := compositions[edition].UnsupportedAppMCP; text != nil {
		return text(locale, p)
	}
	return agenttext.T(locale, "daemon.command_solo_unsupported", p)
}

func editionPlugins(l *RelayLink, edition daemonEdition) []daemonext.DaemonPlugin {
	return compositions[parseDaemonEdition(string(edition))].Plugins(daemonPluginHost{l})
}
