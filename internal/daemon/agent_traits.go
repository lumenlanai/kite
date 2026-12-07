package daemon

import (
	"context"
	"slices"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

func isSelfRuntime(vendor string) bool {
	return agentRows[vendor].self != nil
}

func usesPlanKey(vendor string) bool {
	return agentRows[vendor].plan.key
}

func planKeyAgent() string {
	for _, spec := range wire.SupportedVendors {
		if agentRows[spec.Vendor].plan.key {
			return spec.Name
		}
	}
	return ""
}

func planRunOptions(vendor string) bool {
	return agentRows[vendor].plan.runOptions
}

func needsACPUpgradeNotice(vendor string) bool {
	return agentRows[vendor].acpUpgradeNotice
}

func startBudget(vendor string) time.Duration {
	return agentRows[vendor].startBudget
}

func autoReadsModels(vendor string) bool {
	return agentRows[vendor].models.autoRead
}

func acpModelsHandshake(vendor string) bool {
	row := agentRows[vendor]
	return row.models.acpHandshake && row.acp != nil && row.acp.startManaged == nil
}

func modelCatalog(vendor string) func(string) ([]string, bool) {
	return agentRows[vendor].models.catalog
}

func helpPatternsFor(vendor string) (helpListPatterns, bool) {
	if form := agentRows[vendor].models.help; form != nil {
		return *form, true
	}
	return helpListPatterns{}, false
}

func listCommandFor(vendor string) (agentListCommand, bool) {
	if form := agentRows[vendor].models.list; form != nil {
		return *form, true
	}
	return agentListCommand{}, false
}

func listArgvFor(vendor string) func(context.Context, string, []string) ([]string, bool) {
	if form := agentRows[vendor].models.list; form != nil {
		return form.argv
	}
	return nil
}

func ttyContractFor(vendor string) (runOptionsTTYContract, bool) {
	if form := agentRows[vendor].models.tty; form != nil {
		return *form, true
	}
	return runOptionsTTYContract{}, false
}

func ttyGuardsConfig(vendor string) bool {
	if form := agentRows[vendor].models.tty; form != nil {
		return form.guardConfig
	}
	return false
}

func ttyDenied(vendor string) func(string) bool {
	if form := agentRows[vendor].models.tty; form != nil {
		return form.denied
	}
	return nil
}

func usesHeadlessFeatures(vendor string) bool {
	spec := agentRows[vendor].headless
	return spec != nil && spec.features != nil
}

func rolloutScans(vendor string) bool {
	archive := agentRows[vendor].archive
	return archive != nil && archive.rolloutScan
}

func modelEffortsOnProbe(vendor string) func(context.Context, string, *wire.AgentInfo) {
	row := agentRows[vendor]
	if row.perModelEfforts && row.models.modelEfforts != nil {
		return row.models.modelEfforts.onProbe
	}
	return nil
}

func modelEffortsOnRefresh(vendor string) func(context.Context, string, *zap.Logger, *wire.AgentRunOptionsResponse) {
	row := agentRows[vendor]
	if row.perModelEfforts && row.models.modelEfforts != nil {
		return row.models.modelEfforts.onRefresh
	}
	return nil
}

func accountProbeFor(vendor string) func(context.Context, AgentSpec) agentAccountResult {
	return agentRows[vendor].account.probe
}

func ttyProbeEnv(vendor string) []string {
	key := strings.ToLower(strings.TrimSpace(vendor))
	// Match the instance name, while keeping other shared aliases outside the TTY probe contract.
	if spec, ok := wire.VendorSpecByName(key); ok && spec.Name == key {
		key = spec.Vendor
	} else if _, ok := agentRows[key]; !ok {
		for vendor, row := range agentRows {
			if slices.Contains(row.account.quotaTTYAliases, key) {
				key = vendor
				break
			}
		}
	}
	return quotaTTYEnvironment(agentRows[key].account.quotaTTYEnv...)
}

func processOriginFor(vendor string) func([]string, string) []string {
	return agentRows[vendor].processOrigin
}

func signedInByState(vendor string) func(string) bool {
	return agentRows[vendor].tty.login.signedIn
}

func hasConvProjection(vendor string) bool {
	return agentRows[vendor].conv != nil
}

func convConfigureFor(vendor string) func(*ptySession, string) {
	if form := agentRows[vendor].conv; form != nil {
		return form.configure
	}
	return nil
}

func convInterruptPrefix(vendor string) string {
	if form := agentRows[vendor].conv; form != nil {
		return form.interruptPrefix
	}
	return ""
}

func resumeHistoryGap(vendor string) bool {
	if form := agentRows[vendor].conv; form != nil {
		return form.resumeHistoryGap
	}
	return false
}

func compactScreenFor(vendor string) func(string) convproj.CompactScreen {
	if form := agentRows[vendor].conv; form != nil {
		return form.compactScreen
	}
	return nil
}

func askProofFromDrive(vendor string) bool {
	if form := agentRows[vendor].tty.askPanel; form != nil {
		return form.proofFromDrive
	}
	return false
}

func askFallbackOf(vendor string) askFallback {
	if form := agentRows[vendor].tty.askPanel; form != nil {
		return form.fallback
	}
	return askFallbackNone
}

func askScreenScrollback(vendor string) bool {
	if form := agentRows[vendor].tty.askPanel; form != nil {
		return form.scrollback
	}
	return false
}

func nativePanelFor(vendor string) func([]byte) claudePanelResult {
	return agentRows[vendor].tty.panel
}

func subtaskPathFor(vendor string) func(*ptySession, string) (string, int64, bool) {
	if form := agentRows[vendor].conv; form != nil {
		return form.subtaskPath
	}
	return nil
}

func subtaskOrdinal(vendor string) bool {
	if form := agentRows[vendor].conv; form != nil {
		return form.subtaskTail.ordinal
	}
	return false
}

func switchEffortCommand(vendor string) string {
	if form := agentRows[vendor].tty.switchSpec; form != nil {
		return form.effortCommand
	}
	return ""
}

func switchStashesDraft(vendor string) bool {
	if form := agentRows[vendor].tty.switchSpec; form != nil {
		return form.stashDraft
	}
	return false
}

func switchEffortPersists(vendor string) bool {
	if form := agentRows[vendor].tty.switchSpec; form != nil {
		return form.effortPersists
	}
	return false
}

func switchEchoValue(vendor string) func(string) (string, bool) {
	if form := agentRows[vendor].tty.switchSpec; form != nil {
		return form.echoValue
	}
	return nil
}

func switchEchoAlias(vendor string) func(string, string) bool {
	if form := agentRows[vendor].tty.switchSpec; form != nil {
		return form.echoAlias
	}
	return nil
}
