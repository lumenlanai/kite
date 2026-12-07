package daemon

import (
	"errors"
	"os/exec"
	"strings"
	"syscall"
)

func runtimeOSTooOld(goos string, err error) bool {
	if err == nil {
		return false
	}
	text := err.Error()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		text += " " + string(exit.Stderr)
	}
	var code uint32
	if exit != nil {
		code = uint32(exit.ExitCode())
	}
	return runtimeOSVersionFailure(goos, text, code, err)
}
func runtimeOSVersionFailure(goos, text string, code uint32, err error) bool {
	switch goos {
	case "linux":
		return strings.Contains(text, "GLIBC_") || strings.Contains(text, "GLIBCXX_")
	case "darwin":
		return strings.Contains(text, "Symbol not found") || strings.Contains(text, "was built for newer macOS") || strings.Contains(text, "incompatible library version") || strings.Contains(text, "dyld") && strings.Contains(text, "macOS")
	case "windows":
		return errors.Is(err, syscall.Errno(193)) || strings.Contains(text, "is not a valid Win32 application") || code == 0xc0000135 || code == 0xc0000139 || code == 0xc000007b
	}
	return false
}

func runtimeSecurityFailure(goos string, err error) bool {
	return goos == "windows" && (errors.Is(err, syscall.Errno(225)) || errors.Is(err, syscall.Errno(5)))
}
