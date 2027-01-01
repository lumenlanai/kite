package testenv

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	serverArchive = "kite-server-linux-amd64.tar.gz"
	oldVersion    = "v2.8.0"
	newVersion    = "v2.8.3"
	candidate     = "v2.8.4-rc1"
	nextCandidate = "v2.8.4-rc2"
)

func writeFixture(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatal(err)
	}
}

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	body, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func serverBundle(t *testing.T, tag string) []byte {
	t.Helper()
	var output bytes.Buffer
	gz := gzip.NewWriter(&output)
	tarfile := tar.NewWriter(gz)
	for _, file := range []struct {
		name    string
		content []byte
		mode    int64
	}{
		{"VERSION", []byte(tag + "\n"), 0644},
		{"kite-relay", []byte(relayFixture), 0755},
		{"web/index.html", []byte("<html><script src=\"/assets/index-test.js\"></script></html>"), 0644},
		{"web/assets/index-test.js", []byte("console.log('Kite')"), 0644},
		{"deployments/nginx/nginx.conf", readFixture(t, "../nginx/nginx.conf"), 0644},
		{"addons/preload/demo.zip", []byte("preload package"), 0600},
	} {
		if err := tarfile.WriteHeader(&tar.Header{Name: file.name, Mode: file.mode, Size: int64(len(file.content))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tarfile.Write(file.content); err != nil {
			t.Fatal(err)
		}
	}
	if err := tarfile.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return output.Bytes()
}

func apiRelease(tag string, draft, prerelease, missing bool) map[string]any {
	assets := []map[string]any{}
	for _, name := range []string{"manifest.json", "manifest.json.sig", serverArchive} {
		if missing && name == serverArchive {
			continue
		}
		assets = append(assets, map[string]any{"name": name, "state": "uploaded",
			"browser_download_url": "https://github.com/lumenlanai/kite/releases/download/" + tag + "/" + name})
	}
	return map[string]any{"tag_name": tag, "draft": draft, "prerelease": prerelease, "assets": assets}
}

func writeJSON(t *testing.T, path string, value any) {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, path, raw, 0644)
}

type hostFixture struct {
	root, data, opt, web, nginx, config, bin, upstream string

	signer ed25519.PrivateKey
}

func newHostFixture(t *testing.T) hostFixture {
	t.Helper()
	root := t.TempDir()
	f := hostFixture{
		root: root, data: root + "/var/lib/kite-testenv", opt: root + "/opt/kite", web: root + "/srv/kite/web",
		nginx: root + "/etc/nginx", config: root + "/etc/kite-testenv", bin: root + "/bin", upstream: root + "/github",
	}
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	f.signer = key
	writeFixture(t, root+"/trusted.pem", pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), 0644)
	for _, directory := range []string{f.data + "/backup", f.data + "/public", f.root + "/proc/42", f.nginx + "/conf.d"} {
		if err := os.MkdirAll(directory, 0755); err != nil {
			t.Fatal(err)
		}
	}
	for name, contents := range map[string]string{
		"curl": curlFixture, "systemctl": systemctlFixture, "docker": dockerFixture,
		"nginx": "#!/usr/bin/env bash\nprintf 'nginx %s\\n' \"$*\" >> \"$TEST_ROOT/events\"\n",
		"sync":  syncFixture, "tar": tarFixture,
	} {
		writeFixture(t, f.bin+"/"+name, []byte(contents), 0755)
	}
	writeFixture(t, f.config+"/domain", []byte("kite-test.example\n"), 0644)
	writeFixture(t, f.data+"/state/floor", []byte(oldVersion+"\n"), 0644)
	writeFixture(t, f.data+"/private/relay.log", []byte("电脑端自动更新已就绪：已核对 "+newVersion+" 的更新包。\n"), 0600)
	writeFixture(t, f.root+"/events", nil, 0600)
	writeJSON(t, f.upstream+"/latest", apiRelease(newVersion, false, false, false))
	writeJSON(t, f.upstream+"/list", []any{
		apiRelease(newVersion, false, false, false), apiRelease("v2.8.2", false, false, false),
		apiRelease("v2.8.1", false, true, false), apiRelease(oldVersion, false, false, false),
	})
	for _, version := range []string{oldVersion, newVersion, candidate, nextCandidate} {
		writeJSON(t, f.upstream+"/tag-"+version, apiRelease(version, false, strings.Contains(version, "-rc"), false))
		bundle := serverBundle(t, version)
		f.distribution(t, version, version, bundle, nil)
	}
	return f
}

func (f hostFixture) distribution(t *testing.T, tag, manifestTag string, bundle []byte, signer ed25519.PrivateKey) {
	t.Helper()
	dir := f.upstream + "/" + tag
	digest := fmt.Sprintf("%x", sha256.Sum256(bundle))
	manifest := map[string]any{"version": manifestTag, "minVersion": manifestTag, "artifacts": map[string]string{serverArchive: digest}}
	writeFixture(t, dir+"/"+serverArchive, bundle, 0644)
	writeJSON(t, dir+"/manifest.json", manifest)
	raw := readFixture(t, dir+"/manifest.json")
	if signer == nil {
		signer = f.signer
	}
	writeFixture(t, dir+"/manifest.json.sig", ed25519.Sign(signer, raw), 0644)
}

func (f hostFixture) command(t *testing.T, script string, extra []string, args ...string) ([]byte, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", "-c", `export TEST_PULL_PID=$$; exec "$@"`, "testenv", "./"+script)
	cmd.Args = append(cmd.Args, args...)
	cmd.Env = append(os.Environ(),
		"PATH="+f.bin+":"+os.Getenv("PATH"), "TEST_ROOT="+f.root,
		"KITE_TESTENV_ROOT="+f.root, "KITE_TESTENV_PROC="+f.root+"/proc",
		"KITE_TESTENV_HEALTH_SECONDS=0", "KITE_TESTENV_DAEMON_SECONDS=0",
		"CURL="+f.bin+"/curl", "CURL_RESOLVE="+f.bin+"/curl", "SYSTEMCTL="+f.bin+"/systemctl",
		"DOCKER="+f.bin+"/docker", "NGINX="+f.bin+"/nginx",
	)
	cmd.Env = append(cmd.Env, extra...)
	return cmd.CombinedOutput()
}

func (f hostFixture) invoke(t *testing.T, script string, extra []string, args ...string) {
	t.Helper()
	if out, err := f.command(t, script, extra, args...); err != nil {
		t.Fatalf("%s: %v\n%s", script, err, out)
	}
}

func (f hostFixture) baseline(t *testing.T) {
	t.Helper()
	f.invoke(t, "kite-testenv-pull", nil, "--initial-install", oldVersion, f.upstream+"/"+oldVersion)
	if err := os.Remove(f.data + "/state/first-install"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(f.opt+"/releases/"+oldVersion+"/kite-relay", f.root+"/proc/42/exe"); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, f.root+"/version", []byte(oldVersion), 0600)
	writeFixture(t, f.root+"/events", nil, 0600)
}

func (f hostFixture) latest(t *testing.T) map[string]any {
	t.Helper()
	var receipt map[string]any
	if err := json.Unmarshal(readFixture(t, f.data+"/public/latest.json"), &receipt); err != nil {
		t.Fatal(err)
	}
	return receipt
}

func (f hostFixture) checkVersion(t *testing.T, tag string) {
	t.Helper()
	for link, target := range map[string]string{
		f.opt + "/current":            f.opt + "/releases/" + tag,
		f.web + "/current":            f.web + "/releases/" + tag,
		f.nginx + "/conf.d/kite.conf": f.nginx + "/kite-testenv/releases/" + tag + "/kite.conf",
	} {
		got, err := os.Readlink(link)
		if got != target || err != nil {
			t.Errorf("readlink(%s) = %q, %v; want %q", link, got, err, target)
		}
	}
	if got := string(readFixture(t, f.config+"/daemon-version.env")); got != "KITE_RELAY_DAEMON_VERSION="+tag+"\n" {
		t.Errorf("daemon env = %q", got)
	}
}

func TestBootstrapVerifiesBeforeExtraction(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, wrongKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	bootSHA := fmt.Sprintf("%x", sha256.Sum256(readFixture(t, "bootstrap.sh")))
	fingerprint := fmt.Sprintf("%x", sha256.Sum256(der))
	bundle := serverBundle(t, newVersion)
	for _, test := range []struct{ name, reason string }{
		{"valid", ""}, {"bootstrap sha", "bootstrap_sha256_mismatch"}, {"public key", "key_fingerprint_mismatch"},
		{"signature", "sig_mismatch"}, {"tag mismatch", "version_mismatch"}, {"unstable", "not_stable"},
		{"floor", "below_floor"}, {"package checksum", "asset_mismatch"},
		{"candidate", ""}, {"candidate unpublished", "download_failed"}, {"candidate of the floor", "below_floor"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newHostFixture(t)
			pubfile := f.root + "/trusted.pem"
			writeFixture(t, pubfile, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), 0644)
			tag, manifestTag, floor := newVersion, newVersion, oldVersion
			digest, fp, signer := bootSHA, fingerprint, key
			var extra []string
			if strings.HasPrefix(test.name, "candidate") {
				tag, manifestTag, extra = candidate, candidate, []string{"--candidate", candidate}
			}
			switch test.name {
			case "bootstrap sha":
				digest = strings.Repeat("0", 64)
			case "public key":
				fp = strings.Repeat("0", 64)
			case "signature":
				signer = wrongKey
			case "tag mismatch":
				manifestTag = oldVersion
			case "unstable":
				tag, manifestTag = "v2.8.3-rc1", "v2.8.3-rc1"
			case "floor", "candidate of the floor":
				floor = "v2.8.4"
			}
			if extra == nil {
				writeJSON(t, f.upstream+"/latest", apiRelease(tag, false, false, false))
			} else if test.name == "candidate unpublished" {
				if err := os.Remove(f.upstream + "/tag-" + tag); err != nil {
					t.Fatal(err)
				}
			}
			f.distribution(t, tag, manifestTag, bundle, signer)
			if test.name == "package checksum" {
				writeFixture(t, f.upstream+"/"+tag+"/"+serverArchive, append(slices.Clone(bundle), 0), 0644)
			}
			out, err := f.command(t, "bootstrap.sh", nil, append(extra, "--verify-only", "--domain", "kite-test.example",
				"--public-key", pubfile, "--bootstrap-sha256", digest, "--key-fingerprint", fp, "--floor", floor)...)
			events := string(readFixture(t, f.root+"/events"))
			if test.reason == "" {
				if err != nil || strings.TrimSpace(string(out)) != tag || strings.Count(events, "tar extract") != 1 ||
					!strings.Contains(events, "relay release verify") {
					t.Fatalf("verified setup: output=%q err=%v events=%s", out, err, events)
				}
				return
			}
			if err == nil || !strings.Contains(string(out), test.reason) || strings.Contains(events, "tar extract") {
				t.Fatalf("expected %s before extraction, output=%q err=%v events=%s", test.reason, out, err, events)
			}
		})
	}
}

func TestPullReleaseAndRollback(t *testing.T) {
	for _, test := range []struct{ name, result, reason, fault string }{
		{"installed", "installed", "none", ""},
		{"draft", "", "", "draft"},
		{"prerelease", "", "", "prerelease"},
		{"missing asset", "download_failed", "asset_missing", "missing"},
		{"modified package", "verify_failed", "verify_failed", "tamper"},
		{"health timeout", "rolled_back", "health_timeout", "health"},
		{"dump failed", "backup_failed", "dump_failed", "dump"},
		{"restore check failed", "backup_failed", "restore_check_failed", "restorecheck"},
		{"exhausted", "exhausted", "attempts_exhausted", "dump"},
		{"waiting setup", "", "", "setup"},
		{"reclaim notice", "", "", "notice"},
		{"old log line", "installed", "none", "oldlog"},
		{"stop failed", "stop_failed", "stop_failed", "stop"},
		{"second restart unhealthy", "rolled_back", "health_timeout", "restarthealth"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newHostFixture(t)
			f.baseline(t)
			switch test.fault {
			case "draft", "prerelease", "missing":
				writeJSON(t, f.upstream+"/latest", apiRelease(newVersion, test.fault == "draft", test.fault == "prerelease", test.fault == "missing"))
			case "tamper":
				name := f.upstream + "/" + newVersion + "/" + serverArchive
				writeFixture(t, name, append(readFixture(t, name), 0), 0644)
			case "notice":
				writeFixture(t, f.data+"/state/reclaim-notice", []byte("notice"), 0600)
			}
			env := []string{"TEST_FAULT=" + test.fault}
			rounds := 1
			if test.name == "exhausted" {
				rounds = 3
			}
			for range rounds {
				f.invoke(t, "kite-testenv-pull", env)
			}
			events := string(readFixture(t, f.root+"/events"))
			wantVersion := oldVersion
			if test.result == "installed" {
				wantVersion = newVersion
			}
			f.checkVersion(t, wantVersion)
			if test.result == "" {
				if strings.Contains(events, "systemctl stop") || strings.Contains(events, "systemctl restart") {
					t.Fatalf("relay was interrupted: %s", events)
				}
				if _, err := os.Stat(f.data + "/state/txn.json"); !os.IsNotExist(err) {
					t.Fatalf("active transaction: %v", err)
				}
				return
			}
			receipt := f.latest(t)
			if receipt["result"] != test.result || receipt["reasonCode"] != test.reason {
				t.Fatalf("receipt=%v events=%s", receipt, events)
			}
			if test.result == "installed" {
				wantReady := "ready"
				if test.fault == "oldlog" {
					wantReady = "not_ready"
				}
				if tags, _ := receipt["skippedTags"].([]any); len(tags) != 1 || tags[0] != "v2.8.2" || receipt["daemonRelease"] != wantReady {
					t.Errorf("unexpected receipt %v", receipt)
				}
			}
			if test.result == "rolled_back" {
				wantOrder := []string{"systemctl stop", "DROP DATABASE IF EXISTS kite; CREATE DATABASE kite ", "mysql --defaults-extra-file=/run/kite-testenv/client.cnf kite", "systemctl start"}
				remaining := events[strings.LastIndex(events, "systemctl stop"):]
				for _, operation := range wantOrder {
					i := strings.Index(remaining, operation)
					if i < 0 {
						t.Fatalf("rollback missed %q: %s", operation, events)
					}
					remaining = remaining[i+len(operation):]
				}
			}
			if test.result == "backup_failed" || test.result == "exhausted" {
				files, err := os.ReadDir(f.data + "/backup")
				if err != nil || len(files) != 0 {
					t.Errorf("failed backup became visible: %v %v", files, err)
				}
			}
			if test.result == "exhausted" && strings.Count(events, "mysqldump") != 2 {
				t.Errorf("wrong attempt count: %s", events)
			}
			if test.result == "verify_failed" {
				f.invoke(t, "kite-testenv-pull", env)
				if f.latest(t)["result"] != "exhausted" {
					t.Fatal("bad signature was retried")
				}
			}
		})
	}

	t.Run("staged addon preload is readable by group and others", func(t *testing.T) {
		f := newHostFixture(t)
		f.baseline(t)
		f.invoke(t, "kite-testenv-pull", nil)
		release := f.opt + "/releases/" + newVersion
		for _, name := range []string{"addons", "addons/preload"} {
			info, err := os.Stat(filepath.Join(release, name))
			if err != nil {
				t.Fatal(err)
			}
			if mode := info.Mode().Perm(); mode&0o055 != 0o055 {
				t.Errorf("%s mode = %o, want group/other read and traverse (a+rX)", name, mode)
			}
		}
		info, err := os.Stat(filepath.Join(release, "addons/preload/demo.zip"))
		if err != nil {
			t.Fatal(err)
		}
		if mode := info.Mode().Perm(); mode&0o044 != 0o044 {
			t.Errorf("addons/preload/demo.zip mode = %o, want group/other read (a+rX)", mode)
		}
	})

	t.Run("first install records daemon release", func(t *testing.T) {
		for _, ready := range []bool{true, false} {
			f := newHostFixture(t)
			f.baseline(t)
			writeFixture(t, f.data+"/state/first-install", []byte(oldVersion+"\n"), 0600)
			if ready {
				writeFixture(t, f.data+"/private/relay.log", []byte("电脑端自动更新已就绪：已核对 "+oldVersion+" 的更新包。\n"), 0600)
			}
			f.invoke(t, "kite-testenv-pull", nil)
			want := "not_ready"
			if ready {
				want = "ready"
			}
			if receipt := f.latest(t); receipt["result"] != "installed" || receipt["tag"] != oldVersion || receipt["daemonRelease"] != want {
				t.Fatalf("ready=%v receipt=%v", ready, receipt)
			}
		}
	})

	t.Run("download timeout scales and never hard-caps large packages at 180 seconds", func(t *testing.T) {
		f := newHostFixture(t)
		f.baseline(t)
		f.invoke(t, "kite-testenv-pull", nil)
		events := string(readFixture(t, f.root+"/events"))
		var manifestArgs, assetArgs string
		for _, line := range strings.Split(events, "\n") {
			if !strings.HasPrefix(line, "curl-args ") || !strings.Contains(line, "/releases/download/") {
				continue
			}
			switch {
			case strings.Contains(line, "/"+serverArchive):
				assetArgs = line
			case strings.Contains(line, "/manifest.json"):
				manifestArgs = line
			}
		}
		if assetArgs == "" || manifestArgs == "" {
			t.Fatalf("release downloads were not invoked: %s", events)
		}
		for label, args := range map[string]string{"asset": assetArgs, "manifest": manifestArgs} {
			for _, want := range []string{"--speed-time 60", "--speed-limit 10240"} {
				if !strings.Contains(args, want) {
					t.Errorf("%s download missing %q: %s", label, want, args)
				}
			}
		}
		if !strings.Contains(assetArgs, "--max-time 1462") {
			t.Errorf("large package timeout = %s, want --max-time 1462", assetArgs)
		}
		if !strings.Contains(manifestArgs, "--max-time 600") {
			t.Errorf("manifest timeout = %s, want --max-time 600", manifestArgs)
		}
		if strings.Contains(assetArgs, "--max-time 180") {
			t.Errorf("large package still uses the old 180s cap: %s", assetArgs)
		}
	})

	t.Run("same version heals addon permissions and restarts only when changed", func(t *testing.T) {
		f := newHostFixture(t)
		f.baseline(t)
		writeJSON(t, f.upstream+"/latest", apiRelease(oldVersion, false, false, false))
		addons := f.opt + "/releases/" + oldVersion + "/addons"
		writeFixture(t, f.root+"/events", nil, 0600)
		f.invoke(t, "kite-testenv-pull", nil)
		if events := string(readFixture(t, f.root+"/events")); strings.Contains(events, "systemctl restart") {
			t.Fatalf("healthy addon permissions triggered a restart: %s", events)
		}
		if err := filepath.WalkDir(addons, func(path string, _ os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			return os.Chmod(path, 0700)
		}); err != nil {
			t.Fatal(err)
		}
		writeFixture(t, f.root+"/events", nil, 0600)
		f.invoke(t, "kite-testenv-pull", nil)
		events := string(readFixture(t, f.root+"/events"))
		if !strings.Contains(events, "systemctl restart kite-relay.service") {
			t.Fatalf("healed addon permissions did not restart relay: %s", events)
		}
		for _, path := range []string{addons, addons + "/preload", addons + "/preload/demo.zip"} {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			want := os.FileMode(0o044)
			if info.IsDir() {
				want = 0o055
			}
			if mode := info.Mode().Perm(); mode&want != want {
				t.Errorf("%s mode = %o, want a+rX mask %o", path, mode, want)
			}
		}
		writeFixture(t, f.root+"/events", nil, 0600)
		f.invoke(t, "kite-testenv-pull", nil)
		if events := string(readFixture(t, f.root+"/events")); strings.Contains(events, "systemctl restart") {
			t.Fatalf("healed addon permissions restarted relay again: %s", events)
		}
	})

	t.Run("a failed addon restart is retried from the pending marker", func(t *testing.T) {
		f := newHostFixture(t)
		f.baseline(t)
		writeJSON(t, f.upstream+"/latest", apiRelease(oldVersion, false, false, false))
		addons := f.opt + "/releases/" + oldVersion + "/addons"
		if err := filepath.WalkDir(addons, func(path string, _ os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			return os.Chmod(path, 0700)
		}); err != nil {
			t.Fatal(err)
		}
		writeFixture(t, f.root+"/events", nil, 0600)
		f.invoke(t, "kite-testenv-pull", []string{"TEST_FAULT=restartonce"})
		marker := f.data + "/state/addons-restart-pending"
		if _, err := os.Stat(marker); err != nil {
			t.Fatalf("pending marker was not kept after a failed restart: %v", err)
		}
		if events := string(readFixture(t, f.root+"/events")); !strings.Contains(events, "systemctl restart kite-relay.service") {
			t.Fatalf("first restart was not attempted: %s", events)
		}
		if info, err := os.Stat(addons); err != nil || info.Mode().Perm()&0o055 != 0o055 {
			t.Fatalf("permissions were not healed: %v %v", info, err)
		}
		writeFixture(t, f.root+"/events", nil, 0600)
		f.invoke(t, "kite-testenv-pull", nil)
		if events := string(readFixture(t, f.root+"/events")); !strings.Contains(events, "systemctl restart kite-relay.service") {
			t.Fatalf("the pending restart was not retried: %s", events)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("pending marker remained after a successful restart: %v", err)
		}
		writeFixture(t, f.root+"/events", nil, 0600)
		f.invoke(t, "kite-testenv-pull", nil)
		if events := string(readFixture(t, f.root+"/events")); strings.Contains(events, "systemctl restart") {
			t.Fatalf("a third pull restarted relay without a pending marker: %s", events)
		}
	})

	t.Run("a cross-version upgrade clears a stale addon restart marker", func(t *testing.T) {
		f := newHostFixture(t)
		f.baseline(t)
		marker := f.data + "/state/addons-restart-pending"
		writeFixture(t, marker, []byte(oldVersion+"\n"), 0600)
		f.invoke(t, "kite-testenv-pull", nil)
		if receipt := f.latest(t); receipt["result"] != "installed" || receipt["tag"] != newVersion {
			t.Fatalf("receipt=%v", receipt)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("stale pending marker remained after the upgrade: %v", err)
		}
	})

	t.Run("a pending marker from another version is cleared without a restart", func(t *testing.T) {
		f := newHostFixture(t)
		f.baseline(t)
		writeJSON(t, f.upstream+"/latest", apiRelease(oldVersion, false, false, false))
		addons := f.opt + "/releases/" + oldVersion + "/addons"
		if err := filepath.WalkDir(addons, func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				return os.Chmod(path, 0755)
			}
			return os.Chmod(path, 0644)
		}); err != nil {
			t.Fatal(err)
		}
		marker := f.data + "/state/addons-restart-pending"
		writeFixture(t, marker, []byte("v2.7.0\n"), 0600)
		writeFixture(t, f.root+"/events", nil, 0600)
		f.invoke(t, "kite-testenv-pull", nil)
		if events := string(readFixture(t, f.root+"/events")); strings.Contains(events, "systemctl restart") {
			t.Fatalf("a marker for another version restarted relay: %s", events)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("stale pending marker was not cleared: %v", err)
		}
	})

	t.Run("first install waits for health after an addon permission restart", func(t *testing.T) {
		f := newHostFixture(t)
		f.baseline(t)
		writeFixture(t, f.data+"/state/first-install", []byte(oldVersion+"\n"), 0600)
		addons := f.opt + "/releases/" + oldVersion + "/addons"
		if err := filepath.WalkDir(addons, func(path string, _ os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			return os.Chmod(path, 0700)
		}); err != nil {
			t.Fatal(err)
		}
		writeFixture(t, f.root+"/events", nil, 0600)
		f.invoke(t, "kite-testenv-pull", []string{
			"KITE_TESTENV_HEALTH_SECONDS=5", "KITE_TESTENV_POLL_SECONDS=1", "TEST_HEALTH_FAILS=2",
		})
		receipt := f.latest(t)
		if receipt["result"] != "installed" || receipt["tag"] != oldVersion {
			t.Fatalf("receipt=%v events=%s", receipt, string(readFixture(t, f.root+"/events")))
		}
		if _, err := os.Stat(f.data + "/state/addons-restart-pending"); !os.IsNotExist(err) {
			t.Fatalf("pending marker remained: %v", err)
		}
		if fails := string(readFixture(t, f.root+"/health-fails")); fails != "2" {
			t.Fatalf("health probes failed %s times, want 2", fails)
		}
	})

	// A candidate environment has no login and no timer: one pull must end in a public answer.
	for _, test := range []struct{ name, config, result, reason, fault string }{
		{"candidate installed", candidate, "installed", "none", ""},
		{"candidate before relay listens", candidate, "installed", "none", "slowrelay"},
		{"candidate bad signature", candidate, "verify_failed", "verify_failed", "signature"},
		{"candidate unhealthy", candidate, "rolled_back", "health_timeout", "unhealthy"},
		{"candidate on a first install", candidate, "installed", "none", "first-install"},
		{"candidate not published", "v2.8.9-rc1", "not_deployed", "not_published", ""},
		{"candidate lookup fails", candidate, "not_deployed", "download_failed", "api"},
		{"candidate with old installed program", candidate, "not_deployed", "not_admitted", "oldrelay"},
		{"candidate is not one", newVersion, "not_deployed", "candidate_invalid", "setup"},
		{"candidate file unreadable", oldVersion, "not_deployed", "candidate_invalid", "directory"},
		{"candidate and pin", candidate, "not_deployed", "config_conflict", "pin"},
		{"candidate before setup", candidate, "not_deployed", "waiting_setup", "setup"},
		{"candidate not declared", "", "", "", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newHostFixture(t)
			f.baseline(t)
			env := []string{"TEST_FAULT=" + test.fault}
			switch test.fault {
			case "signature":
				_, other, err := ed25519.GenerateKey(rand.Reader)
				if err != nil {
					t.Fatal(err)
				}
				f.distribution(t, candidate, candidate, serverBundle(t, candidate), other)
			case "unhealthy":
				env = append(env, "TEST_BAD_VERSION="+candidate)
			case "slowrelay":
				env = append(env, "KITE_TESTENV_HEALTH_SECONDS=5")
			case "first-install":
				writeFixture(t, f.data+"/state/first-install", []byte(oldVersion+"\n"), 0600)
			case "directory":
				if err := os.Mkdir(f.config+"/candidate", 0755); err != nil {
					t.Fatal(err)
				}
			case "pin":
				writeFixture(t, f.config+"/pin", []byte(oldVersion+"\n"), 0644)
			}
			if test.config == "" {
				// Even a release that lost its prerelease mark is not taken without being named.
				writeJSON(t, f.upstream+"/latest", apiRelease(candidate, false, false, false))
			} else if test.fault != "directory" {
				writeFixture(t, f.config+"/candidate", []byte(test.config+"\n"), 0644)
			}
			f.invoke(t, "kite-testenv-pull", env)
			events := string(readFixture(t, f.root+"/events"))
			if strings.Contains(events, "/releases/latest") != (test.config == "") {
				t.Fatalf("wrong release lookup: %s", events)
			}
			want, tag := oldVersion, test.config
			if test.result == "installed" {
				want = candidate
			}
			f.checkVersion(t, want)
			if test.result == "" {
				if _, err := os.Stat(f.data + "/public/latest.json"); !os.IsNotExist(err) || strings.Contains(events, "systemctl stop") {
					t.Fatalf("undeclared candidate was handled: %v %s", err, events)
				}
				return
			}
			receipt := f.latest(t)
			if receipt["tag"] != tag || receipt["result"] != test.result || receipt["reasonCode"] != test.reason {
				t.Fatalf("receipt=%v events=%s", receipt, events)
			}
			if test.fault == "first-install" && receipt["daemonRelease"] != "ready" {
				t.Fatalf("receipt=%v", receipt)
			}
			if test.result != "not_deployed" {
				return
			}
			f.invoke(t, "kite-testenv-pull", env)
			files, err := os.ReadDir(f.data + "/private/receipts")
			if err != nil || len(files) != 1 || strings.Contains(events, "systemctl stop") {
				t.Fatalf("repeated refusal: receipts=%v err=%v events=%s", files, err, events)
			}
			if _, err := os.Stat(f.data + "/state/tags/" + tag + ".json"); !os.IsNotExist(err) {
				t.Fatalf("refusal used up an attempt: %v", err)
			}
		})
	}

	t.Run("candidate falls back to the previous candidate", func(t *testing.T) {
		f := newHostFixture(t)
		f.baseline(t)
		writeFixture(t, f.config+"/candidate", []byte(candidate+"\n"), 0644)
		f.invoke(t, "kite-testenv-pull", nil)
		writeFixture(t, f.config+"/candidate", []byte(nextCandidate+"\n"), 0644)
		f.invoke(t, "kite-testenv-pull", []string{"TEST_BAD_VERSION=" + nextCandidate})
		f.checkVersion(t, candidate)
		if receipt := f.latest(t); receipt["result"] != "rolled_back" || receipt["previousTag"] != candidate {
			t.Fatalf("receipt=%v", receipt)
		}
	})

	t.Run("candidate running replaces an earlier refusal", func(t *testing.T) {
		f := newHostFixture(t)
		f.baseline(t)
		writeFixture(t, f.config+"/candidate", []byte(candidate+"\n"), 0644)
		f.invoke(t, "kite-testenv-pull", nil)
		// A later failed pull does not take back the receipt of a running candidate.
		f.invoke(t, "kite-testenv-pull", []string{"TEST_FAULT=api"})
		if f.latest(t)["result"] != "installed" {
			t.Fatalf("running candidate was rewritten: %v", f.latest(t))
		}
		f.invoke(t, "kite-testenv-pull", []string{"TEST_FAULT=setup"})
		if f.latest(t)["result"] != "not_deployed" {
			t.Fatal("refusal was not published")
		}
		f.invoke(t, "kite-testenv-pull", nil)
		if receipt := f.latest(t); receipt["result"] != "installed" || receipt["tag"] != candidate {
			t.Fatalf("receipt=%v", receipt)
		}
	})

	t.Run("candidate file without a tag follows releases", func(t *testing.T) {
		f := newHostFixture(t)
		f.baseline(t)
		writeFixture(t, f.config+"/candidate", []byte("\n"), 0644)
		f.invoke(t, "kite-testenv-pull", nil)
		f.checkVersion(t, newVersion)
	})

	t.Run("removing a bad candidate file restores the receipt", func(t *testing.T) {
		f := newHostFixture(t)
		f.baseline(t)
		writeFixture(t, f.config+"/candidate", []byte("oops\n"), 0644)
		f.invoke(t, "kite-testenv-pull", nil)
		if err := os.Remove(f.config + "/candidate"); err != nil {
			t.Fatal(err)
		}
		writeJSON(t, f.upstream+"/latest", apiRelease(oldVersion, false, false, false))
		f.invoke(t, "kite-testenv-pull", nil)
		if receipt := f.latest(t); receipt["result"] != "installed" || receipt["tag"] != oldVersion {
			t.Fatalf("receipt=%v", receipt)
		}
	})

	t.Run("interrupted refusal is not an attempt", func(t *testing.T) {
		f := newHostFixture(t)
		f.baseline(t)
		writeFixture(t, f.config+"/candidate", []byte(candidate+"\n"), 0644)
		f.invokeInterrupted(t, []string{"TEST_FAULT=setup", "TEST_INTERRUPT=receipt"})
		f.invoke(t, "kite-testenv-pull", nil)
		f.checkVersion(t, candidate)
		if _, err := os.Stat(f.data + "/state/tags/" + candidate + ".json"); !os.IsNotExist(err) {
			t.Fatalf("interrupted refusal used up an attempt: %v", err)
		}
	})
}

func TestRecoverInterruptedRelease(t *testing.T) {
	for _, test := range []struct {
		name, phase, result, version, fault string
		boot                                bool
	}{
		{"stage", "S1", "interrupted", oldVersion, "", false},
		{"stop", "S2", "interrupted", oldVersion, "", false},
		{"backup", "S3", "interrupted", oldVersion, "", false},
		{"relay-link", "S4-relay", "interrupted", oldVersion, "", false},
		{"web-link", "S4-web", "interrupted", oldVersion, "", false},
		{"nginx-link", "S4-nginx", "interrupted", oldVersion, "", false},
		{"health", "S5", "rolled_back", oldVersion, "", false},
		{"daemon-release", "S6", "installed", newVersion, "", false},
		{"rollback", "S7", "rolled_back", oldVersion, "health", false},
		{"boot-restore", "S5", "rolled_back", oldVersion, "", true},
		{"boot-advance", "S6", "installed", newVersion, "", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newHostFixture(t)
			f.baseline(t)
			env := []string{"TEST_INTERRUPT=" + test.phase, "TEST_FAULT=" + test.fault}
			f.invokeInterrupted(t, env)
			if test.boot {
				f.invoke(t, "kite-testenv-recover", nil, "--boot")
				f.checkVersion(t, test.version)
				if !strings.Contains(string(readFixture(t, f.root+"/events")), "systemctl --no-block start kite-testenv-pull.service") {
					t.Fatal("boot did not schedule health checks after relay startup")
				}
				start := exec.CommandContext(t.Context(), f.bin+"/systemctl", "start", "kite-relay.service")
				start.Env = append(os.Environ(), "TEST_ROOT="+f.root)
				if out, err := start.CombinedOutput(); err != nil {
					t.Fatalf("boot relay: %v %s", err, out)
				}
				f.invoke(t, "kite-testenv-pull", nil)
			} else {
				f.invoke(t, "kite-testenv-recover", nil)
			}
			f.checkVersion(t, test.version)
			receipt := f.latest(t)
			if receipt["result"] != test.result {
				t.Fatalf("recover got %v; want %s", receipt, test.result)
			}
			f.invoke(t, "kite-testenv-recover", nil)
			files, err := os.ReadDir(f.data + "/private/receipts")
			if err != nil || len(files) != 1 || f.latest(t)["attemptId"] != receipt["attemptId"] {
				t.Fatalf("recovery replay: receipts=%v err=%v", files, err)
			}
		})
	}
}

func TestPinnedReleaseUsesVerifiedRetainedDistribution(t *testing.T) {
	f := newHostFixture(t)
	f.baseline(t)
	f.invoke(t, "kite-testenv-pull", nil)
	writeFixture(t, f.config+"/pin", []byte(oldVersion+"\n"), 0644)
	writeFixture(t, f.root+"/events", nil, 0600)
	f.invoke(t, "kite-testenv-pull", nil)
	f.checkVersion(t, oldVersion)
	events := string(readFixture(t, f.root+"/events"))
	if strings.Contains(events, "/releases/download/") ||
		!strings.Contains(events, "relay release verify") ||
		!strings.Contains(events, "/releases/tags/"+oldVersion) ||
		f.latest(t)["daemonAhead"] != true {
		t.Fatalf("pinned release bypassed retained verification: %s", events)
	}
	if err := os.Remove(f.config + "/pin"); err != nil {
		t.Fatal(err)
	}
	f.invoke(t, "kite-testenv-pull", nil)
	f.checkVersion(t, newVersion)
}

func (f hostFixture) invokeInterrupted(t *testing.T, env []string) {
	t.Helper()
	out, err := f.command(t, "kite-testenv-pull", env)
	if err == nil || !strings.Contains(err.Error(), "killed") {
		t.Fatalf("expected abrupt interruption: %v %s", err, out)
	}
}

func TestPublicReceiptProjectionAndReplay(t *testing.T) {
	f := newHostFixture(t)
	f.baseline(t)
	f.invoke(t, "kite-testenv-pull", nil)
	before := f.latest(t)
	var got []string
	for field := range before {
		got = append(got, field)
	}
	slices.Sort(got)
	want := []string{"assetSha256", "attemptId", "daemonAhead", "daemonRelease", "finishedAt", "health", "manifestSha256", "previousTag", "reasonCode", "result", "schema", "severity", "skippedTags", "tag"}
	if !slices.Equal(got, want) {
		t.Fatalf("unexpected public fields %v", got)
	}
	for _, name := range []string{"latest.json", "index.json"} {
		if err := os.Remove(f.data + "/public/" + name); err != nil {
			t.Fatal(err)
		}
	}
	f.invoke(t, "kite-testenv-publish", nil)
	if f.latest(t)["attemptId"] != before["attemptId"] {
		t.Fatal("attempt ID changed on replay")
	}
	var index []json.RawMessage
	if err := json.Unmarshal(readFixture(t, f.data+"/public/index.json"), &index); err != nil || len(index) != 1 {
		t.Fatalf("index entries %d: %v", len(index), err)
	}
}

const relayFixture = `#!/usr/bin/env bash
set -eu
printf 'relay %s\n' "$*" >> "$TEST_ROOT/events"
case "$2" in
    stable) [[ "$3" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] ;;
    compare)
        if [[ "$3" == "$4" ]]; then echo 0
        elif [[ "$(printf '%s\n' "$3" "$4" | sort -V | tail -1)" == "$3" ]]; then echo 1
        else echo -1; fi ;;
    admit)
        [[ "${TEST_FAULT:-}" != oldrelay || " $* " != *" --allow-candidate "* ]] || exit 2
        [[ "$4" != *-rc* || " $* " == *" --allow-candidate "* ]] ;;
    verify)
        dir=$4
        openssl pkeyutl -verify -pubin -inkey "$TEST_ROOT/trusted.pem" -rawin -in "$dir/manifest.json" \
            -sigfile "$dir/manifest.json.sig" >/dev/null
        expected=$(jq -er '.artifacts["kite-server-linux-amd64.tar.gz"]' "$dir/manifest.json")
        actual=$(sha256sum "$dir/kite-server-linux-amd64.tar.gz")
        [[ "${actual%% *}" == "$expected" ]] ;;
esac
`

const curlFixture = `#!/usr/bin/env bash
set -euo pipefail
original="$*"
output=/dev/stdout headers= write= endpoint=
while (($#)); do
    case "$1" in
        -o) output=$2; shift 2 ;;
        -D) headers=$2; shift 2 ;;
        -w) write=$2; shift 2 ;;
        -H|--proto|--proto-redir|--max-time|--max-filesize|--speed-time|--speed-limit|--resolve|--noproxy) shift 2 ;;
        http*) endpoint=$1; shift ;;
        *) shift ;;
    esac
done
printf 'curl %s\n' "$endpoint" >> "$TEST_ROOT/events"
printf 'curl-args %s\n' "$original" >> "$TEST_ROOT/events"
base="$TEST_ROOT/github"
case "$endpoint" in
    */releases/latest) cat "$base/latest" > "$output" ;;
    */releases/tags/*)
        [[ "${TEST_FAULT:-}" != api ]] || exit 22
        if [[ -f "$base/tag-${endpoint##*/}" ]]; then cat "$base/tag-${endpoint##*/}" > "$output"
        elif [[ -n "$write" ]]; then printf '404'; exit 0
        else exit 22; fi ;;
    *'releases?per_page=30') cat "$base/list" > "$output" ;;
    */releases/download/*) cat "$base/${endpoint#*/download/}" > "$output" ;;
    */readyz)
        if [[ -n "${TEST_HEALTH_FAILS:-}" && -f "$TEST_ROOT/restarted" ]]; then
            fails=0
            [[ ! -f "$TEST_ROOT/health-fails" ]] || fails=$(<"$TEST_ROOT/health-fails")
            if (( fails < TEST_HEALTH_FAILS )); then
                printf '%s' $((fails + 1)) > "$TEST_ROOT/health-fails"
                exit 22
            fi
        fi
        if [[ "${TEST_FAULT:-}" == health && $(<"$TEST_ROOT/version") == v2.8.3 ]]; then exit 22; fi
        if [[ "${TEST_BAD_VERSION:-}" == "$(cat "$TEST_ROOT/version")" ]]; then exit 22; fi
        if [[ "${TEST_FAULT:-}" == restarthealth && -f "$TEST_ROOT/restarted" && $(<"$TEST_ROOT/version") == v2.8.3 ]]; then exit 22; fi
        echo '{"ready":true}' > "$output" ;;
    */solo-auth/status)
        if [[ "${TEST_FAULT:-}" == slowrelay && ! -f "$TEST_ROOT/listening" ]]; then touch "$TEST_ROOT/listening"; exit 7; fi
        if [[ "${TEST_FAULT:-}" == setup ]]; then echo '{"initialized":false}' > "$output"
        else echo '{"initialized":true}' > "$output"; fi ;;
    */kite-testenv/latest.json) cat "$TEST_ROOT/var/lib/kite-testenv/public/latest.json" > "$output" ;;
    */kite-testenv/missing-*) printf '404'; exit 0 ;;
    */assets/*) echo 'void 0;' > "$output" ;;
    */) echo '<script src="/assets/index-test.js"></script>' > "$output" ;;
    *) exit 23 ;;
esac
if [[ -n "$headers" ]]; then printf 'ETag: "test"\r\nContent-Type: application/json\r\n' > "$headers"; fi
if [[ -n "$write" ]]; then printf '200'; fi
`

const systemctlFixture = `#!/usr/bin/env bash
set -euo pipefail
printf 'systemctl %s\n' "$*" >> "$TEST_ROOT/events"
case "$1" in
    stop) [[ "${TEST_FAULT:-}" != stop ]] ;;
    show) echo 42 ;;
    start|restart)
        if [[ "$1" == restart && "${TEST_FAULT:-}" == restartonce && ! -f "$TEST_ROOT/restart-failed" ]]; then
            touch "$TEST_ROOT/restart-failed"
            exit 1
        fi
        current="$TEST_ROOT/opt/kite/current"
        readlink -f "$current/kite-relay" | xargs -r -I{} ln -sfn "{}" "$TEST_ROOT/proc/42/exe"
        version=$(<"$current/VERSION")
        printf '%s' "$version" > "$TEST_ROOT/version"
        if [[ "$1" == restart ]]; then
            touch "$TEST_ROOT/restarted"
            if [[ "${TEST_FAULT:-}" != oldlog ]]; then
                printf '电脑端自动更新已就绪：已核对 %s 的更新包。\n' "$version" >> "$TEST_ROOT/var/lib/kite-testenv/private/relay.log"
            fi
        fi ;;
esac
`

const dockerFixture = `#!/usr/bin/env bash
set -euo pipefail
printf 'docker %s\n' "$*" >> "$TEST_ROOT/events"
case "$*" in
    *mysqldump*)
        printf 'CREATE TABLE example (id int);\n'
        [[ "${TEST_FAULT:-}" != dump ]] ;;
    *'COUNT(*)'*) echo 1 ;;
    *'client.cnf kite_restorecheck')
        cat >/dev/null
        [[ "${TEST_FAULT:-}" != restorecheck ]] ;;
    *'client.cnf kite') cat >/dev/null ;;
esac
`

const syncFixture = `#!/usr/bin/env bash
set -eu
if [[ "${TEST_INTERRUPT:-}" == receipt && "${2:-}" == */private/receipts/*.new.* ]]; then
    kill -KILL "$TEST_PULL_PID"
    exit 1
fi
if [[ -n "${TEST_INTERRUPT:-}" && "${2:-}" == "$TEST_ROOT/var/lib/kite-testenv/state" ]]; then
    file="$TEST_ROOT/var/lib/kite-testenv/state/txn.json"
    if [[ -f "$file" && "$(jq -r .phase "$file")" == "$TEST_INTERRUPT" ]]; then
        kill -KILL "$TEST_PULL_PID"
    fi
fi
`

const tarFixture = `#!/usr/bin/env bash
set -eu
printf 'tar extract\n' >> "$TEST_ROOT/events"
exec /usr/bin/tar "$@"
`
