package relay

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/lib/release"
)

var daemonReleaseKey ed25519.PublicKey

func (a *App) installAddonCapabilities() {
	if edition := installedProvider[ext.AddonEdition](a.plugins, nil); edition != nil {
		a.addonDefaults = slices.Clone(edition.DefaultAddons())
		a.addonFirstPartyHosts = slices.Clone(edition.FirstPartyHosts())
	}
	if edition := a.opsEdition(); edition != nil {
		a.addonOpsOverlay = edition.CatalogOverlay
	}
}

var appliedOptions struct {
	sync.Mutex
	names    []string
	fallback string
}

// ApplyOptions installs the process' edition compositions once.
func ApplyOptions(opts Options) error {
	var key ed25519.PublicKey
	if len(opts.DaemonReleasePublicKeyPEM) != 0 {
		var err error
		key, err = release.ParsePublicKeyPEM(opts.DaemonReleasePublicKeyPEM)
		if err != nil {
			return fmt.Errorf("relay: daemon release public key: %w", err)
		}
	}
	if len(opts.Compositions) == 0 && opts.DefaultEdition == "" {
		daemonReleaseKey = key
		return nil
	}
	names := make([]string, 0, len(opts.Compositions))
	seen := make(map[string]bool, len(opts.Compositions))
	for _, composition := range opts.Compositions {
		name := composition.Name
		switch {
		case name == "":
			return errors.New("relay: composition name is empty")
		case name == "solo":
			return errors.New(`relay: composition "solo" is built in`)
		case seen[name]:
			return errors.New("duplicate relay composition: " + name)
		case composition.Plugins == nil:
			return fmt.Errorf("relay: composition %s has no Plugins", name)
		}
		seen[name] = true
		names = append(names, name)
	}
	fallback := opts.DefaultEdition
	if fallback == "" {
		fallback = "solo"
	}
	if fallback != "solo" && !seen[fallback] {
		return fmt.Errorf("relay: default edition %s is not registered", fallback)
	}
	appliedOptions.Lock()
	defer appliedOptions.Unlock()
	if appliedOptions.names != nil {
		if slices.Equal(appliedOptions.names, names) && appliedOptions.fallback == opts.DefaultEdition {
			daemonReleaseKey = key
			return nil
		}
		return fmt.Errorf("relay: compositions already applied as %s", strings.Join(appliedOptions.names, ","))
	}
	for _, composition := range opts.Compositions {
		registerRelayComposition(composition.Name, composition.Plugins, composition.Offline)
	}
	defaultEdition = fallback
	appliedOptions.names, appliedOptions.fallback = names, opts.DefaultEdition
	daemonReleaseKey = key
	return nil
}

// Configure resolves the edition and loads the same configuration used by Run.
func Configure(edition string, plugins []ext.RelayPlugin) (*Config, []ext.RelayPlugin, error) {
	if edition == "" {
		edition = relayEdition().Name
	}
	if plugins == nil {
		plugins = relayPluginsFor(edition)
	}
	cfg, err := LoadConfig(ext.Edition{Name: edition, Caps: relayCaps(plugins)})
	return cfg, plugins, err
}

type relayComposition func() []ext.RelayPlugin

var defaultEdition = "solo"
var relayCompositions = make(map[string]relayComposition)
var compiledCompositions []relayComposition
var offlineCompositions []relayComposition

// registerRelayComposition registers a validated entrypoint composition or the built-in solo edition.
// Offline tools in the shared distribution are callable without an explicit deployment edition.
func registerRelayComposition(name string, compose relayComposition, offline bool) {
	if _, exists := relayCompositions[name]; exists {
		panic("duplicate relay composition: " + name)
	}
	relayCompositions[name] = compose
	compiledCompositions = append(compiledCompositions, compose)
	if offline {
		offlineCompositions = append(offlineCompositions, compose)
	}
	for _, plugin := range compose() {
		registerPluginTablePolicies(plugin)
		if provider, ok := plugin.(ext.AuditKindProvider); ok {
			for _, kind := range provider.AuditKinds() {
				auditStandaloneKinds[kind] = struct{}{}
			}
		}
		if provider, ok := plugin.(ext.KeyReplyProvider); ok && providerKeyReply == nil {
			providerKeyReply = provider.KeyReplyView
		}
	}
}

// soloRelay reports whether this relay runs the personal single-user edition.
// Edition decisions stay in the composition root (G-OS1).
func (cfg *Config) soloRelay() bool { return cfg != nil && cfg.Edition == "solo" }

func relayPluginsFor(edition string) []ext.RelayPlugin {
	if edition == "" {
		edition = defaultEdition
	}
	if compose := relayCompositions[edition]; compose != nil {
		return compose()
	}
	return nil
}

// Static catalogs and migration inventories enumerate compiled providers in registration order.
func bundledRelayPlugins() []ext.RelayPlugin {
	var plugins []ext.RelayPlugin
	for _, compose := range compiledCompositions {
		plugins = append(plugins, compose()...)
	}
	return plugins
}

// relayEdition 是组合根在读配置之前定下的版本：名字取 KITE_RELAY_EDITION（取值是否合法由 LoadConfig 判），
// 能力取这一版装上的插件。
func relayEdition() ext.Edition {
	name := strings.TrimSpace(env("KITE_RELAY_EDITION", defaultEdition))
	return ext.Edition{Name: name, Caps: relayCaps(relayPluginsFor(name))}
}

func validateRelayEdition(name string) error {
	if _, registered := relayCompositions[name]; !registered {
		return errors.New("KITE_RELAY_EDITION must be cloud, solo or team")
	}
	return nil
}

func loadRelayMCPConfig(cfg *Config, getenv func(string, string) string) error {
	var policy mcpPrivateUpstreamPolicy
	switch cfg.Edition {
	case "solo":
		policy.defaultScopes = "user"
	case "cloud":
		policy.requireNone = true
	}
	return cfg.loadMCPConfig(getenv, policy)
}

func commandsFor(plugins []ext.RelayPlugin) []ext.RelaySubcommand {
	var commands []ext.RelaySubcommand
	for _, p := range plugins {
		if provider, ok := p.(ext.CommandProvider); ok {
			commands = append(commands, provider.Commands()...)
		}
		if provider, ok := p.(ext.OfflineCommandProvider); ok {
			commands = append(commands, provider.OfflineCommands(offlineStorageSource{plugins: plugins})...)
		}
	}
	return commands
}

func startupCommands() []ext.RelaySubcommand {
	commands := []ext.RelaySubcommand{releaseCommand, modelKeysCommand}
	if strings.TrimSpace(os.Getenv("KITE_RELAY_EDITION")) == "" && len(offlineCompositions) > 0 {
		// The shared binary is also the offline tool in existing installation and packaging scripts.
		for _, compose := range offlineCompositions {
			commands = append(commands, commandsFor(compose())...)
		}
		return commands
	}
	return append(commands, commandsFor(relayPluginsFor(relayEdition().Name))...)
}

func installedArchiveOpener(plugins []ext.RelayPlugin) ext.ArchiveOpener {
	for _, p := range plugins {
		if provider, ok := p.(ext.ArchiveProvider); ok {
			return provider.OSSArchive()
		}
	}
	return nil
}

func loadBundledSettings(cfg *Config) error {
	for _, p := range relayPluginsFor(cfg.Edition) {
		if loader, ok := p.(ext.EditionSettingsLoader); ok {
			deployment := cfg.deploymentConfiguration()
			loader.LoadEditionSettings(&deployment)
			cfg.applyDeploymentConfiguration(deployment)
		}
		cfg.registerPluginConfigKeys(p)
	}
	settings, err := loadReleaseSettings()
	cfg.release = settings
	return err
}

func prepareBundledPlugins(app *App) []ext.RelayPlugin {
	plugins := app.pluginInstances()
	for _, p := range plugins {
		if provider, ok := p.(ext.ServicePreparer); ok {
			provider.PrepareServices(app)
		}
	}
	return plugins
}

// Both pre-start callbacks and edition startup use the same instances.
func (a *App) pluginInstances() []ext.RelayPlugin {
	a.bundleOnce.Do(func() { a.bindPluginInstances(a.plugins) })
	return a.bundledPlugins
}

func (a *App) bindPluginInstances(plugins []ext.RelayPlugin) {
	a.bundledPlugins = plugins
	for _, plugin := range plugins {
		if binder, ok := plugin.(ext.HostBinder); ok {
			binder.BindHost(a)
		}
	}
}

func declareAppCaches(app *App) {
	app.appRuns = newAppRunStore(nil, app.cache)
	for _, plugin := range app.pluginInstances() {
		if binder, ok := plugin.(ext.AppRunBinder); ok {
			binder.BindAppRuns(app)
		}
	}
}
func (a *App) prepareActionRepositories(deps AppDeps) {
	settings := a.cfg.release
	a.laneGitHTTP = settings.laneGitClient()
	a.actionGitHubRead = newGitHubReadClient(settings.githubAPI, settings.githubToken)
	a.actionGitHubPublic = newGitHubReadClient(settings.githubAPI, "")
	if settings.githubToken != "" {
		a.resumePRReader = a.actionGitHubRead.githubPRFact
		a.readRepositoryRuns = a.actionGitHubRead.readRepositoryRuns
	}
	if !settings.enabled {
		return
	}
	repo := deps.ReleaseProfiles
	if repo == nil {
		if pg, ok := deps.DB.(*MySQLStore); ok && pg != nil {
			repo = &mysqlReleaseProfiles{pg}
		} else {
			repo = newMemoryReleaseProfiles()
		}
	}
	a.profileRegistry = &releaseProfileRegistry{repo: repo, profiles: settings.profiles, log: a.log}
	a.accountReadableRepos = a.profileRegistry.readableRepositories
	a.startLifecycleExtensions = append(a.startLifecycleExtensions, func(ctx context.Context, _ *lifecycleWorker) { a.profileRegistry.syncReleaseProfiles(ctx) })
}
