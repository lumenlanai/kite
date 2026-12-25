package relay

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"text/template"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/lib/release"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// relay 在服务端渲染 sh 和 ps1 安装脚本。连接地址优先取 InstallBaseURL，未配置时取请求的基址。
// 下载源、固定版本和账号服务配置随部署设置注入，安装脚本无需按域名分支。
//
// 脚本本身公开可读（curl|sh 一键），无 CORS、无鉴权——里面没有任何机器凭证；token 走 daemon
// 设备授权后存系统 keyring，安装脚本不再粘 token。

//go:embed installtmpl/install.sh.tmpl installtmpl/install.ps1.tmpl installtmpl/text.*.json
var installTemplates embed.FS

var installText = map[string]map[string]string{
	"zh": loadInstallText("zh"),
	"en": loadInstallText("en"),
}

func loadInstallText(locale string) map[string]string {
	raw, err := installTemplates.ReadFile("installtmpl/text." + locale + ".json")
	if err != nil {
		panic(err)
	}
	var catalog map[string]string
	if err := json.Unmarshal(raw, &catalog); err != nil {
		panic(err)
	}
	return catalog
}

var installEnvFuncs = template.FuncMap{
	"shLine":           func(key, value string) string { return strings.ReplaceAll(key+"="+value, "'", "'\"'\"'") },
	"psLine":           func(key, value string) string { return strings.ReplaceAll(key+"="+value, "'", "''") },
	"eco":              func(key string) string { return (sessiontools.TextOverlay{}).Unit(key, nil) },
	"t":                func(key string) string { return installText["zh"][key] },
	"nonInteractivePS": func() string { return ext.InstallPowerShellNonInteractive },
}

var (
	installSHTmpl  = template.Must(template.New("install.sh.tmpl").Funcs(installEnvFuncs).ParseFS(installTemplates, "installtmpl/install.sh.tmpl"))
	installPS1Tmpl = template.Must(template.New("install.ps1.tmpl").Funcs(installEnvFuncs).ParseFS(installTemplates, "installtmpl/install.ps1.tmpl"))
)

// installParams 是渲染安装脚本的模板上下文（全部从 relay 配置 / 请求域名推导）。
type installParams = ext.InstallParams

// installScriptParams 据 relay 配置 + 请求 host 算出渲染参数。
//
// 域名自适应：优先用 InstallBaseURL（部署侧按对外域名配死，最稳）；未配时回落请求 Host
// （同源代理 / 多域共用一个 relay 时也能产对的脚本）。
func (a *App) installScriptParams(c *gin.Context) installParams {
	base := a.cfg.InstallBaseURL
	if base == "" {
		base = requestBaseURL(c)
	}
	environment := a.installEnvironment
	if a.daemonRelease != nil {
		const mirrorKey = "KITE_DAEMON_RELEASE_MIRROR"
		environment = maps.Clone(environment)
		delete(environment, mirrorKey)
		if mirror, ok := release.MirrorBase(a.cfg.DaemonReleaseBase); ok && !release.IsOSSReleaseBase(mirror) {
			if environment == nil {
				environment = make(map[string]string)
			}
			environment[mirrorKey] = mirror
		}
	}
	return installParams{
		Environment:       environment,
		RelayWS:           daemonWSFromBase(base),
		DaemonReleaseBase: a.cfg.DaemonReleaseBase,
		DaemonVersion:     a.cfg.DaemonVersion,
		WindowsInstallURL: strings.TrimRight(base, "/") + "/install.ps1",
	}
}

// getInstallSH 渲染并返回 Linux / macOS 安装脚本（text/x-shellscript）。
func (a *App) getInstallSH(c *gin.Context) {
	a.renderInstall(c, installSHTmpl, "text/x-shellscript; charset=utf-8")
}

// getInstallPS1 渲染并返回 Windows PowerShell 安装脚本。
func (a *App) getInstallPS1(c *gin.Context) {
	a.renderInstall(c, installPS1Tmpl, "text/plain; charset=utf-8")
}

func (a *App) renderInstall(c *gin.Context, tmpl *template.Template, contentType string) {
	c.Header("Content-Type", contentType)
	c.Header("Cache-Control", "no-store")
	if err := a.executeInstallForLocale(c.Writer, tmpl, a.installScriptParams(c), a.installLocale(c.Query("lang"))); err != nil {
		// 已开始写响应体，无法再改状态码；记日志即可。
		a.log.Warn("install 脚本渲染失败")
		c.Status(http.StatusInternalServerError)
	}
}

func (a *App) installLocale(requested string) string {
	if validLocale(requested) {
		return requested
	}
	return string(teamDeploymentLocale(a.cfg.DefaultLocale))
}

func (a *App) executeInstall(w io.Writer, tmpl *template.Template, params installParams) error {
	return a.executeInstallForLocale(w, tmpl, params, a.installLocale(""))
}

func (a *App) executeInstallForLocale(w io.Writer, tmpl *template.Template, params installParams, locale string) error {
	editionTemplate, err := tmpl.Clone()
	if err != nil {
		return err
	}
	editionTemplate.Funcs(template.FuncMap{
		"eco": func(key string) string {
			if locale == "en" {
				return agenttext.T(agenttext.EN, key, nil)
			}
			return a.textOverlay.Unit(key, nil)
		},
		"t": func(key string) (string, error) {
			value, ok := installText[locale][key]
			if !ok {
				return "", fmt.Errorf("install %s: missing text key %q", locale, key)
			}
			return value, nil
		},
	})
	manifest, stop := a.installManifest(params.DaemonVersion)
	page := installPage{installParams: params}
	if stop == "" {
		ok := false
		if page.Programs, ok = installPrograms(manifest); !ok {
			stop = "install_incomplete"
		}
	}
	if stop != "" {
		return writeInstallStop(w, tmpl.Name() == installPS1Tmpl.Name(), installText[locale][stop])
	}
	page.DaemonVersion = manifest.Version
	// 先写进内存：渲染出错时不送出半截脚本。
	var script bytes.Buffer
	if err := editionTemplate.Execute(&script, page); err != nil {
		return err
	}
	_, err = w.Write(script.Bytes())
	return err
}

// installProgram 是脚本对一个平台要核对的两份摘要。
type installProgram struct{ OS, Arch, Daemon, Launcher string }

type installPage struct {
	installParams
	Programs []installProgram
}

var installDigest = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)

// installManifest 取本次安装要对照的已验签清单；取不到时回用户该看的那条文案。
// 不用 daemonReleaseVerified：它在没有检查器或版本为空时放行。
func (a *App) installManifest(version string) (*release.Manifest, string) {
	const unverified, checking = "install_unverified", "install_checking"
	check := a.installRelease
	if check == nil {
		check = a.daemonRelease
	}
	if check == nil {
		return nil, unverified
	}
	check.mu.Lock()
	defer check.mu.Unlock()
	key := version
	if key == "" {
		key = latestDaemonRelease
	}
	target := check.targets[key]
	if target != nil && target.state == daemonReleaseChecking {
		return nil, checking
	}
	manifest := check.verified[version]
	if version == "" {
		manifest = check.latest
	}
	if target == nil || target.state != daemonReleaseVerified || manifest == nil {
		return nil, unverified
	}
	return manifest, ""
}

// installPrograms 要求清单里两个程序的各平台条目齐全。
func installPrograms(manifest *release.Manifest) ([]installProgram, bool) {
	var programs []installProgram
	for _, system := range []string{"linux", "darwin", "windows"} {
		for _, arch := range []string{"amd64", "arm64"} {
			suffix := system + "-" + arch
			if system == "windows" {
				suffix += ".exe"
			}
			daemon, launcher := manifest.Artifacts["kite-daemon-"+suffix], manifest.Artifacts["kite-launcher-"+suffix]
			if !installDigest.MatchString(daemon) || !installDigest.MatchString(launcher) {
				return nil, false
			}
			programs = append(programs, installProgram{system, arch, strings.ToLower(daemon), strings.ToLower(launcher)})
		}
	}
	return programs, true
}

// daemonWSFromBase 把 https://host[:port] 推导成 wss://host[:port]/v1/daemon/connect。
// http→ws（本地调试）。base 不含 scheme 时按 https 处理。
func daemonWSFromBase(base string) string {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		return ""
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		// base 可能是没有 URL scheme 的主机名，例如 "kite.example.com"。
		return "wss://" + strings.TrimPrefix(strings.TrimPrefix(base, "https://"), "http://") + "/v1/daemon/connect"
	}
	scheme := "wss"
	if u.Scheme == "http" {
		scheme = "ws"
	}
	return scheme + "://" + u.Host + "/v1/daemon/connect"
}

// requestBaseURL 从请求推导对外 base（含反代头 X-Forwarded-Proto / Host）。
func requestBaseURL(c *gin.Context) string {
	scheme := "https"
	if proto := c.GetHeader("X-Forwarded-Proto"); proto != "" {
		scheme = proto
	} else if c.Request.TLS == nil {
		scheme = "http"
	}
	host := c.Request.Host
	if fwd := c.GetHeader("X-Forwarded-Host"); fwd != "" {
		host = fwd
	}
	if host == "" {
		return ""
	}
	return scheme + "://" + host
}
