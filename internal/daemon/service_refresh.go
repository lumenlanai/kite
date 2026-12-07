package daemon

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"text/template"

	"github.com/kardianos/service"
)

var serviceUnitHome = os.UserHomeDir
var reloadUserService = func() error {
	b, err := newSysCmd(context.Background(), "systemctl", "--user", "daemon-reload").CombinedOutput()
	if err != nil {
		return fmt.Errorf("重载服务定义失败: %w: %s", err, b)
	}
	return nil
}

// refreshRunningService updates the on-disk definition without unloading the live service.
// Its next normal restart adopts the new definition; running sessions remain untouched.
func refreshRunningService(c *service.Config) error {
	home, err := serviceUnitHome()
	if err != nil {
		return err
	}
	executable := c.Executable
	if executable == "" {
		executable, err = os.Executable()
	} else {
		executable, err = filepath.Abs(executable)
	}
	if err != nil {
		return err
	}
	var path, source string
	var data any
	funcs := template.FuncMap{
		"cmd":       func(s string) string { return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"` },
		"cmdEscape": func(s string) string { return strings.ReplaceAll(s, " ", `\x20`) },
		"bool": func(v bool) string {
			if v {
				return "true"
			}
			return "false"
		},
	}
	switch runtime.GOOS {
	case "linux":
		path = filepath.Join(home, ".config/systemd/user", c.Name+".service")
		source = kiteSystemdScript
		data = struct {
			*service.Config
			Path                       string
			HasOutputFileSupport       bool
			ReloadSignal, PIDFile      string
			LimitNOFILE                int
			Restart, SuccessExitStatus string
			LogOutput                  bool
			LogDirectory               string
		}{c, executable, true, "", "", -1, "always", "", false, ""}
	case "darwin":
		path = filepath.Join(home, "Library/LaunchAgents", c.Name+".plist")
		source = kiteLaunchdConfig
		data = struct {
			*service.Config
			Path                                string
			KeepAlive, RunAtLoad, SessionCreate bool
			StandardOutPath, StandardErrorPath  string
		}{c, executable, true, false, false, filepath.Join(home, c.Name+".out.log"), filepath.Join(home, c.Name+".err.log")}
	default:
		return fmt.Errorf("当前系统不支持保留运行中的服务")
	}
	t, err := template.New("unit").Funcs(funcs).Parse(source)
	if err != nil {
		return err
	}
	var out bytes.Buffer
	if err = t.Execute(&out, data); err != nil {
		return err
	}
	old, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if bytes.Equal(old, out.Bytes()) {
		return nil
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".kite-unit-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err = tmp.Chmod(0644); err == nil {
		_, err = tmp.Write(out.Bytes())
	}
	if err == nil {
		err = tmp.Close()
	} else {
		_ = tmp.Close()
	}
	if err != nil {
		return err
	}
	if err = os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	if runtime.GOOS == "linux" {
		return reloadUserService()
	}
	return nil
}
