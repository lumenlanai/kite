package ext

import (
	"fmt"
	"net/url"
	"strings"
)

type InstallCommandSet struct{ Unix, Windows string }

// InstallPowerShellNonInteractive is shared by templates and command wrappers.
const InstallPowerShellNonInteractive = `[Console]::IsInputRedirected -or -not [Environment]::UserInteractive -or ([Environment]::GetCommandLineArgs() -match '^-(c|command|f|file|noni|noninteractive|e|ec|encodedcommand)$')`

func ValidInstallBase(base string) bool {
	parsed, err := url.Parse(base)
	return err == nil && parsed.Hostname() != "" && (parsed.Scheme == "https" || parsed.Scheme == "http") &&
		parsed.User == nil && parsed.RawQuery == "" && !parsed.ForceQuery && !strings.ContainsAny(base, "\"'‘’‚‛“”„‟\\\r\n$`#")
}

// InstallCommands renders commands for validated script URLs and a server-issued code.
func InstallCommands(unixURL, windowsURL, code string, hasTrustStep bool) InstallCommandSet {
	return InstallCommandSet{
		Unix:    fmt.Sprintf(`{ printf '%%s\n' 'url = "%s"' 'header = "X-Kite-Install-Code: %s"' | curl -fsSL -K - || printf '%%s\n' "printf '%%s\n' '✗ %s' >&2; exit 1"; } | sh`, unixURL, code, installDownloadFailure(unixURL, hasTrustStep)),
		Windows: fmt.Sprintf(`& { [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor 3072; try { $s = irm -UseBasicParsing -Headers @{ 'X-Kite-Install-Code' = '%s' } '%s' } catch { Write-Host ('✗ %s：' + $_.Exception.Message) -ForegroundColor Red; if (%s) { exit 1 }; $global:LASTEXITCODE = 1; return }; iex $s }`, code, windowsURL, installDownloadFailure(windowsURL, hasTrustStep), InstallPowerShellNonInteractive),
	}
}

func installDownloadFailure(scriptURL string, hasTrustStep bool) string {
	var host string
	if parsed, err := url.Parse(scriptURL); err == nil {
		host = parsed.Host
	}
	if hasTrustStep {
		return fmt.Sprintf("没能从 %s 下载安装程序。第一次在这台电脑上接入时，先执行「信任本服务器」那条命令；否则确认这台电脑能打开 https://%s", host, host)
	}
	return fmt.Sprintf("没能从 %s 下载安装程序。确认这台电脑能打开 https://%s，再执行一次。", host, host)
}
