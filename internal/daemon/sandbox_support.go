package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

const (
	sandboxEnableScript = `# sandbox_userns_enable：$1=agent $2=src_path $3=src_sha256 $4=copy_name $5=profile_body
d=/usr/local/lib/kite/sandbox/$1
install -d -o root -g root -m 0755 "$d"
rm -f "$d/.incoming"
install -o root -g root -m 0600 "$2" "$d/.incoming"
printf '%s  %s\n' "$3" "$d/.incoming" | sha256sum -c --quiet || { rm -f "$d/.incoming"; exit 1; }
chmod 0755 "$d/.incoming"
mv -f "$d/.incoming" "$d/$4"
p=/etc/apparmor.d/kite-$1
printf '%s' "$5" > "$p.incoming"
chmod 0644 "$p.incoming"
mv -f "$p.incoming" "$p"
apparmor_parser -r "$p"
`
	sandboxDisableScript = `# sandbox_userns_disable：$1=agent
apparmor_parser -R "/etc/apparmor.d/kite-$1" 2>/dev/null || true
rm -f "/etc/apparmor.d/kite-$1"
rm -rf "/usr/local/lib/kite/sandbox/$1"
`
	sandboxCopies = "/usr/local/lib/kite/sandbox"
)

var sandboxSourcePath = regexp.MustCompile(`^[A-Za-z0-9._/+-]+$`)
var sandboxTemplateLink atomic.Pointer[RelayLink]
var systemSandbox = sandboxFS{
	sys: "/sys", proc: "/proc", profiles: "/etc/apparmor.d",
	copyDir:   func(agent string) string { return filepath.Join(sandboxCopies, agent) },
	rootOwned: sandboxRootOwned,
}

type sandboxFS struct {
	sys, proc, profiles string
	copyDir             func(string) string
	rootOwned           func(string) bool
	mu                  sync.Mutex
	hashes              map[string]sandboxHash
}

type sandboxHash struct {
	dev, ino uint64
	size     int64
	mtime    time.Time
	sum      string
}

type sandboxDetection struct {
	fingerprint string
	copyPath    string
	stale       bool
}

func (fs *sandboxFS) orSystem() *sandboxFS {
	if fs == nil {
		return &systemSandbox
	}
	return fs
}

func sandboxProfileText(agent, copyPath string) string {
	return fmt.Sprintf("abi <abi/4.0>,\ninclude <tunables/global>\n\nprofile kite-%[1]s %[2]s flags=(unconfined) {\n  userns,\n  include if exists <local/kite-%[1]s>\n}\n", agent, copyPath)
}

func sandboxStatField(info os.FileInfo, name string) (uint64, bool) {
	stat := reflect.Indirect(reflect.ValueOf(info.Sys()))
	if !stat.IsValid() || stat.Kind() != reflect.Struct {
		return 0, false
	}
	field := stat.FieldByName(name)
	if !field.CanUint() {
		return 0, false
	}
	return field.Uint(), true
}

// The entire path must be protected, including the copy itself. Lstat
// rejects symlinks along the path even when they currently point at root files.
func sandboxRootOwned(path string) bool {
	for current := path; ; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err != nil || info.Mode().Perm()&0o022 != 0 {
			return false
		}
		uid, ok := sandboxStatField(info, "Uid")
		if !ok || uid != 0 || current == path && !info.Mode().IsRegular() || current != path && !info.IsDir() {
			return false
		}
		if current == filepath.Dir(current) {
			return true
		}
	}
}

func (fs *sandboxFS) sha256(path string) (string, error) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	dev, hasDev := sandboxStatField(info, "Dev")
	ino, hasIno := sandboxStatField(info, "Ino")
	record := sandboxHash{dev: dev, ino: ino, size: info.Size(), mtime: info.ModTime()}
	if cached := fs.hashes[path]; cached.sum != "" && hasDev && hasIno &&
		cached.dev == dev && cached.ino == ino && cached.size == record.size && cached.mtime.Equal(record.mtime) {
		return cached.sum, nil
	}
	f, err := openNoBlock(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return "", fmt.Errorf("sandbox source changed while opening %s", path)
	}
	digest := sha256.New()
	if _, err := io.Copy(digest, f); err != nil {
		return "", err
	}
	record.sum = hex.EncodeToString(digest.Sum(nil))
	if hasDev && hasIno {
		if fs.hashes == nil {
			fs.hashes = make(map[string]sandboxHash)
		}
		fs.hashes[path] = record
	}
	return record.sum, nil
}

func sandboxExecutable(path string) bool {
	if !filepath.IsAbs(path) || !sandboxSourcePath.MatchString(path) {
		return false
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	_, err = exec.LookPath(path)
	return err == nil
}

func (fs *sandboxFS) detectSandboxSupport(vendor, src string) sandboxDetection {
	row, _ := rowFor(vendor)
	if runtime.GOOS != "linux" || !row.tty.sandboxUserns || !sandboxExecutable(src) {
		return sandboxDetection{}
	}
	read := func(root, path string) string {
		raw, _ := os.ReadFile(filepath.Join(root, path))
		return strings.TrimSpace(string(raw))
	}
	if read(fs.sys, "module/apparmor/parameters/enabled") != "Y" ||
		read(fs.proc, "sys/kernel/apparmor_restrict_unprivileged_userns") != "1" ||
		read(fs.proc, "sys/kernel/unprivileged_userns_clone") == "0" {
		return sandboxDetection{}
	}
	out := sandboxDetection{fingerprint: "none"}
	copyPath := filepath.Join(fs.copyDir(vendor), filepath.Base(src))
	profile, err := os.ReadFile(filepath.Join(fs.profiles, "kite-"+vendor))
	if err != nil || string(profile) != sandboxProfileText(vendor, copyPath) ||
		!sandboxExecutable(copyPath) || !fs.rootOwned(copyPath) {
		return out
	}
	sourceHash, err := fs.sha256(src)
	if err != nil {
		return out
	}
	copyHash, err := fs.sha256(copyPath)
	if err != nil {
		return out
	}
	if sourceHash != copyHash {
		out.stale = true
		return out
	}
	return sandboxDetection{fingerprint: "grant:" + copyHash[:12], copyPath: copyPath}
}

func sandboxResolveSource(bin string) string {
	if bin == "" {
		return ""
	}
	if filepath.Base(bin) == bin {
		var ok bool
		bin, ok = resolveAgentBin(bin)
		if !ok {
			return ""
		}
	}
	// A configured relative path can resolve differently in each workspace.
	if !filepath.IsAbs(bin) {
		return ""
	}
	src, err := filepath.EvalSymlinks(bin)
	if err != nil {
		return ""
	}
	return src
}

func (fs *sandboxFS) sandboxLaunchBin(vendor, bin string) (string, sandboxDetection) {
	row, _ := rowFor(vendor)
	if runtime.GOOS != "linux" || !row.tty.sandboxUserns {
		return bin, sandboxDetection{}
	}
	state := fs.detectSandboxSupport(vendor, sandboxResolveSource(bin))
	if state.copyPath != "" {
		return state.copyPath, state
	}
	return bin, state
}

func (s sandboxDetection) sandboxState(refused bool) *wire.AgentSandbox {
	switch {
	case s.copyPath != "" && refused:
		return &wire.AgentSandbox{State: "failed"}
	case s.copyPath != "":
		return &wire.AgentSandbox{State: "enabled"}
	case s.stale:
		return &wire.AgentSandbox{State: "stale"}
	case s.fingerprint == "none" && refused:
		return &wire.AgentSandbox{State: "suggested"}
	default:
		return nil
	}
}

func sandboxTemplateSource(agent string) string {
	cfg := &Config{}
	if link := sandboxTemplateLink.Load(); link != nil && link.cfg != nil {
		cfg = link.cfg
	}
	return sandboxResolveSource(cfg.AgentSpecFor(agent).Bin)
}

func sandboxTemplateAgents() []string {
	var agents []string
	for _, spec := range wire.SupportedVendors {
		vendor := wire.VendorOf(spec.Name)
		if agentRows[vendor].tty.sandboxUserns {
			if src := sandboxTemplateSource(vendor); src != "" {
				if _, ok := resolveAgentBin(src); ok {
					agents = append(agents, vendor)
				}
			}
		}
	}
	return agents
}

func sandboxDeriveEnable(args map[string]string) (adminDerived, error) {
	agent := args["agent"]
	src := sandboxTemplateSource(agent)
	if src == "" {
		return adminDerived{}, &adminTemplateError{Code: "agent_unavailable"}
	}
	if !sandboxExecutable(src) {
		return adminDerived{}, &adminTemplateError{Code: "src_rejected"}
	}
	sum, err := systemSandbox.sha256(src)
	if err != nil {
		return adminDerived{}, &adminTemplateError{Code: "src_rejected"}
	}
	name := filepath.Base(src)
	d := sandboxDeriveDisable(args)
	d.positional = append(d.positional, src, sum, name, sandboxProfileText(agent, filepath.Join(sandboxCopies, agent, name)))
	d.positionalNames = append(d.positionalNames, "src_path", "src_sha256", "copy_name", "profile_body")
	return d, nil
}

func sandboxDeriveDisable(args map[string]string) adminDerived {
	agent := args["agent"]
	vendor, _ := wire.VendorSpecByName(agent)
	return adminDerived{positional: []string{agent}, positionalNames: []string{"agent"}, summaryParams: map[string]string{"agent": vendor.Display}}
}

func sandboxTemplateFinished(args map[string]string, _ string) {
	if link := sandboxTemplateLink.Load(); link != nil {
		if agent := link.refreshSandboxSupport(args["agent"]); agent != "" {
			link.startSandboxProbe(agent)
		}
	}
}

func init() {
	param := adminParam{name: "agent", values: sandboxTemplateAgents}
	registerAdminTemplate(adminTemplate{
		name: "sandbox_userns_enable", platforms: []string{"linux"}, params: []adminParam{param},
		derive: sandboxDeriveEnable, script: sandboxEnableScript, timeout: 120 * time.Second,
		summary: map[string]string{
			"zh": agenttext.T(agenttext.ZH, "admin_run.sandbox_userns_enable", nil),
			"en": agenttext.T(agenttext.EN, "admin_run.sandbox_userns_enable", nil),
		},
		initiators: adminWeb | adminAgent, noPasswordTrial: false, onFinished: sandboxTemplateFinished,
	})
	registerAdminTemplate(adminTemplate{
		name: "sandbox_userns_disable", platforms: []string{"linux"}, params: []adminParam{param},
		derive: func(args map[string]string) (adminDerived, error) { return sandboxDeriveDisable(args), nil },
		script: sandboxDisableScript, timeout: 30 * time.Second,
		summary: map[string]string{
			"zh": agenttext.T(agenttext.ZH, "admin_run.sandbox_userns_disable", nil),
			"en": agenttext.T(agenttext.EN, "admin_run.sandbox_userns_disable", nil),
		},
		initiators: adminWeb | adminAgent, noPasswordTrial: false, onFinished: sandboxTemplateFinished,
	})
}
