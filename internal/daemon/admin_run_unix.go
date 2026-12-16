//go:build linux || darwin

package daemon

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"github.com/charmbracelet/x/termios"
	"github.com/creack/pty"
	"golang.org/x/sys/unix"

	"github.com/lumenlanai/kite/wire"
)

func adminAvailability(cfg *Config, sudoPath, shellPath, pamDir string) wire.AdminRunAvailability {
	out := wire.AdminRunAvailability{Templates: []wire.AdminTemplateInfo{}}
	switch {
	case cfg.ContainerMode:
		out.Reason = "container"
	case !cfg.AllowShell:
		out.Reason = "terminal_off"
	case !trustedAdminBinary(sudoPath, true) || !trustedAdminBinary(shellPath, false):
		out.Reason = "sudo_missing"
	case adminPAMExtraAuth(pamDir):
		out.Reason = "extra_auth"
	default:
		out.Available = true
		out.Templates = listAdminTemplates()
	}
	return out
}

func trustedAdminBinary(path string, setuid bool) bool {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	info, err := os.Stat(real)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&022 != 0 ||
		info.Mode().Perm()&0111 == 0 || setuid && info.Mode()&os.ModeSetuid == 0 {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Uid == 0
}

func adminPAMExtraAuth(dir string) bool {
	services := []string{"sudo"}
	if runtime.GOOS == "darwin" {
		services = append(services, "sudo_local")
	}
	for _, service := range services {
		found, includes := scanAdminPAM(filepath.Join(dir, service))
		if found {
			return true
		}
		if runtime.GOOS == "linux" {
			for _, include := range includes {
				if found, _ := scanAdminPAM(filepath.Join(dir, include)); found {
					return true
				}
			}
		}
	}
	return false
}

func scanAdminPAM(path string) (bool, []string) {
	f, err := os.Open(path)
	if err != nil {
		return false, nil
	}
	defer f.Close()
	var includes []string
	for scan := bufio.NewScanner(f); scan.Scan(); {
		line, _, _ := strings.Cut(scan.Text(), "#")
		fields := strings.Fields(line)
		for i, field := range fields {
			switch strings.TrimSuffix(filepath.Base(field), ".so") {
			case "pam_fprintd", "pam_u2f", "pam_yubico", "pam_google_authenticator", "pam_oath", "pam_tid", "pam_watchid", "pam_howdy":
				return true, nil
			}
			switch field {
			case "@include", "include", "substack":
				if i+1 < len(fields) && adminEnumValue.MatchString(fields[i+1]) {
					includes = append(includes, fields[i+1])
				}
			}
		}
	}
	return false, includes
}

func withAdminPTYFD(f *os.File, fn func(int) error) error {
	raw, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var operationErr error
	if err := raw.Control(func(fd uintptr) { operationErr = fn(int(fd)) }); err != nil {
		return err
	}
	return operationErr
}

func echoOffNow(master *os.File) bool {
	off := false
	err := withAdminPTYFD(master, func(fd int) error {
		attr, err := termios.GetTermios(fd)
		if err == nil {
			off = attr.Lflag&unix.ECHO == 0
		}
		return err
	})
	return err == nil && off
}

func setExclusive(slave *os.File) error {
	return withAdminPTYFD(slave, func(fd int) error {
		return unix.IoctlSetInt(fd, unix.TIOCEXCL, 0)
	})
}

func resizeAdminPTY(master *os.File, cols, rows int) error {
	size := &unix.Winsize{
		Col: uint16(max(20, min(cols, 200))),
		Row: uint16(max(5, min(rows, 60))),
	}
	return withAdminPTYFD(master, func(fd int) error {
		return unix.IoctlSetWinsize(fd, unix.TIOCSWINSZ, size)
	})
}

func startAdminPTY(argv []string, sudoPath string, cols, rows int) (*os.File, *exec.Cmd, error) {
	master, slave, err := pty.Open()
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = slave.Close() }()
	fd, err := unix.FcntlInt(master.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		_ = master.Close()
		return nil, nil, err
	}
	if err := unix.SetNonblock(fd, true); err != nil {
		_ = unix.Close(fd)
		_ = master.Close()
		return nil, nil, err
	}
	pollable := os.NewFile(uintptr(fd), master.Name())
	_ = master.Close()
	master = pollable
	if err := setExclusive(slave); err != nil {
		_ = master.Close()
		return nil, nil, err
	}
	if err := resizeAdminPTY(master, cols, rows); err != nil {
		_ = master.Close()
		return nil, nil, err
	}
	home, _ := os.UserHomeDir()
	lang := "C.UTF-8"
	if runtime.GOOS == "darwin" {
		lang = "en_US.UTF-8"
	}
	cmd := &exec.Cmd{
		Path: sudoPath, Args: argv,
		Dir: "/",
		Env: []string{
			"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
			"TERM=xterm-256color", "LANG=" + lang, "HOME=" + home,
		},
		Stdout: slave, Stderr: slave,
		SysProcAttr: &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 1},
	}
	if err := cmd.Start(); err != nil {
		_ = master.Close()
		return nil, nil, err
	}
	return master, cmd, nil
}
