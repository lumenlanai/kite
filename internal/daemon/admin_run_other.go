//go:build !linux && !darwin

package daemon

import (
	"errors"
	"os"
	"os/exec"

	"github.com/lumenlanai/kite/wire"
)

var errAdminPlatform = errors.New("platform_unsupported")

func adminAvailability(*Config, string, string, string) wire.AdminRunAvailability {
	return wire.AdminRunAvailability{Reason: "platform_unsupported", Templates: []wire.AdminTemplateInfo{}}
}

func echoOffNow(*os.File) bool { return false }

func resizeAdminPTY(*os.File, int, int) error { return errAdminPlatform }

func startAdminPTY([]string, string, int, int) (*os.File, *exec.Cmd, error) {
	return nil, nil, errAdminPlatform
}
