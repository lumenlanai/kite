package relay

import (
	"regexp"
	"runtime/debug"

	"github.com/lumenlanai/kite/lib/release"
	"github.com/lumenlanai/kite/wire"
)

const coreModulePath = "github.com/lumenlanai/kite"

// Only a tagged release has a release page; pseudo-versions and dirty builds do not match.
var coreReleaseTag = regexp.MustCompile(`^v\d+\.\d+\.\d+(-[0-9A-Za-z.]+)?$`)

// kiteVersion reports the product version and the core release it is built on.
// The open-source relay is the core module itself; other editions depend on it.
func (a *App) kiteVersion() wire.KiteVersion {
	read := a.readBuildInfo
	if read == nil {
		read = debug.ReadBuildInfo
	}
	out := wire.KiteVersion{Version: buildVersion}
	info, ok := read()
	if !ok {
		return out
	}
	core := ""
	if info.Main.Path == coreModulePath {
		core = buildVersion
	}
	for _, dep := range info.Deps {
		if dep.Path != coreModulePath {
			continue
		}
		if dep.Replace == nil {
			core = dep.Version
		} else if dep.Replace.Path == coreModulePath {
			core = dep.Replace.Version
		}
	}
	if coreReleaseTag.MatchString(core) {
		out.CoreVersion, out.CoreReleaseURL = core, release.OSSReleaseBase+"/tag/"+core
	}
	return out
}
