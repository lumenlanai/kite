package daemon

import (
	"os"
	pathpkg "path"
	"path/filepath"
	"runtime"
	"strings"
)

func managedEnvironmentRoot() string {
	m := dshManaged()
	if m == nil || m.root == "" {
		return ""
	}
	return filepath.Dir(m.root)
}

// managedCleanPath supports injected Windows semantics on Linux too. Native
// symlink resolution is attempted before falling back to this literal form.
func managedCleanPath(value, goos string) string {
	value = filepath.Clean(value)
	if goos == "windows" {
		value = strings.Trim(value, "\"")
		value = strings.ToLower(strings.ReplaceAll(value, "\\", "/"))
		value = pathpkg.Clean(value)
	}
	return strings.TrimRight(value, "/\\")
}

func managedPathWithin(candidate, root, goos string) bool {
	if root == "" || candidate == "" {
		return false
	}
	inside := func(value, base string) bool {
		value, base = managedCleanPath(value, goos), managedCleanPath(base, goos)
		sep := string(filepath.Separator)
		if goos == "windows" {
			sep = "/"
		}
		return value == base || strings.HasPrefix(value, base+sep)
	}
	if inside(candidate, root) {
		return true
	}
	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		resolved = filepath.Clean(candidate)
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		resolvedRoot = filepath.Clean(root)
	}
	return inside(resolved, resolvedRoot)
}

func managedValueContainsRoot(value, root, goos string) bool {
	if root == "" {
		return false
	}
	if goos == "windows" {
		value = strings.ToLower(strings.ReplaceAll(value, "\\", "/"))
		root = managedCleanPath(root, goos)
	}
	return strings.Contains(value, root)
}

func managedPathList(value, root, goos string, otherVariable bool) string {
	sep := ":"
	if goos == "windows" {
		sep = ";"
	}
	parts := strings.Split(value, sep)
	kept := parts[:0]
	for _, part := range parts {
		if managedPathWithin(part, root, goos) || otherVariable && managedValueContainsRoot(part, root, goos) {
			continue
		}
		kept = append(kept, part)
	}
	return strings.Join(kept, sep)
}

func managedEnvKey(key, want, goos string) bool {
	if goos == "windows" {
		return strings.EqualFold(key, want)
	}
	return key == want
}

// scrubManagedPATHEntries is shared by daemon PATH repair and child env
// filtering. Variable spelling and all surviving list entries stay unchanged.
func scrubManagedPATHEntries(env []string, root, goos string) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		key, value, ok := strings.Cut(entry, "=")
		if ok && managedEnvKey(key, "PATH", goos) {
			entry = key + "=" + managedPathList(value, root, goos, false)
		}
		out = append(out, entry)
	}
	return out
}

// managedRuntimeEnvironment removes conflicting managed-runtime paths. Ephemeral variables are
// appended last without interpreting their values, including private paths.
func managedRuntimeEnvironment(base []string, root, goos string, ephemeral []string) []string {
	filtered := make([]string, 0, len(base)+len(ephemeral))
	for _, entry := range base {
		key, value, ok := strings.Cut(entry, "=")
		if !ok {
			filtered = append(filtered, entry)
			continue
		}
		if managedEnvKey(key, dshAgentsDirEnv, goos) || managedEnvKey(key, dshBinEnv, goos) {
			continue
		}
		if !managedEnvKey(key, "PATH", goos) {
			value = managedPathList(value, root, goos, true)
			if value == "" && managedValueContainsRoot(entry, root, goos) {
				continue
			}
			entry = key + "=" + value
		}
		filtered = append(filtered, entry)
	}
	filtered = scrubManagedPATHEntries(filtered, root, goos)
	return append(filtered, ephemeral...)
}

func scrubDaemonManagedPATH() {
	for _, entry := range scrubManagedPATHEntries(os.Environ(), managedEnvironmentRoot(), runtime.GOOS) {
		key, value, ok := strings.Cut(entry, "=")
		if ok && managedEnvKey(key, "PATH", runtime.GOOS) {
			_ = os.Setenv(key, value)
		}
	}
}
