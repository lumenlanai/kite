package daemon

import (
	"encoding/json"
	"os"
	"os/exec"
	"testing"
)

// TestDSHRealHeadlessLauncher observes production argv, then forwards it
// unchanged to the actual locked DSH. Only the
// runtime HOME is isolated so normal DSH session/profile initialization cannot
// touch the fixture representing the user's existing configuration. Selection
// staging and cleanup still execute in the parent runRemoteAgent environment.
// Capture contains public argv/path facts and config hashes only; env and patch bodies are never
// captured. No secret is printed or persisted by this helper.
func TestDSHRealHeadlessLauncher(t *testing.T) {
	if os.Getenv(dshRealLaunchHelper) != "1" {
		return
	}
	start := -1
	for i, a := range os.Args {
		if a == "--" {
			start = i + 1
			break
		}
	}
	if start < 0 {
		os.Exit(125)
	}
	args := append([]string(nil), os.Args[start:]...)
	headless := false
	for i, a := range args {
		if a == "--profile" && i+1 < len(args) && args[i+1] == "headless" {
			headless = true
		}
	}
	if headless {
		paths, without, err := dshRealPatchArgs(args)
		if err != nil {
			os.Exit(125)
		}
		captured := dshRealHeadlessLaunch{Args: args, Patches: paths}
		for _, p := range paths {
			_, err := os.Stat(p)
			captured.Present = append(captured.Present, err == nil)
			digest, err := dshRealOverlayDigest(p)
			if err != nil {
				os.Exit(125)
			}
			captured.ConfigDigests = append(captured.ConfigDigests, digest)
		}
		b, err := json.Marshal(captured)
		if err != nil {
			os.Exit(125)
		}
		if err := os.WriteFile(os.Getenv(dshRealLaunchCapture), b, 0600); err != nil {
			os.Exit(125)
		}
		// Fault only the actual forwarding edge. Product still creates and cleans
		// its overlay; native request evidence must detect the missing selection.
		if os.Getenv("KITE_DSH_TEST_BREAK") == "headless-selection" {
			args = without
		}
	}
	cmd := exec.Command(os.Getenv(dshRealNativeBin), args...)
	cmd.Env = dshRealEnv(os.Getenv(dshRealRuntimeHome), os.Getenv("DSH_PERMISSION_MODE"))
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			os.Exit(exit.ExitCode())
		}
		os.Exit(125)
	}
	os.Exit(0)
}
