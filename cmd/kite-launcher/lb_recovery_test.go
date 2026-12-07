package main

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/lumenlanai/kite/internal/selfupdate"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		if os.Getenv("LB_TEST_SLOW") == "1" {
			time.Sleep(30 * time.Second)
		}
		fmt.Println("kite-daemon v1")
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestLBSteadyPayloadVanished(t *testing.T) {
	dir := t.TempDir()
	daemon := selfupdate.DaemonPath(dir)
	writeBin(t, selfupdate.OldPath(dir), "OLD")
	sum, err := selfupdate.FileSHA256(selfupdate.OldPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if err := selfupdate.WriteLauncherStatus(dir, selfupdate.LauncherStatus{CurrentVersion: "v2", OldVersion: "v1", OldSHA256: sum}); err != nil {
		t.Fatal(err)
	}
	decideRollback(dir, daemon, quietLogger())
	if got := readFile(t, daemon); got != "OLD" {
		t.Fatalf("restored %q", got)
	}
	status, err := selfupdate.ReadLauncherStatus(dir)
	if err != nil {
		t.Fatal(err)
	}
	if status.Reason != "payload_vanished" || status.VanishedVersion != "v2" || status.Evidence != "sha256" {
		t.Fatalf("status=%+v", status)
	}
}
func TestLBMissingAndTamperedBackup(t *testing.T) {
	for _, tampered := range []bool{false, true} {
		t.Run(map[bool]string{false: "missing", true: "tampered"}[tampered], func(t *testing.T) {
			dir := t.TempDir()
			if tampered {
				writeBin(t, selfupdate.OldPath(dir), "changed")
				if err := selfupdate.WriteLauncherStatus(dir, selfupdate.LauncherStatus{OldSHA256: "bad"}); err != nil {
					t.Fatal(err)
				}
			}
			decideRollback(dir, selfupdate.DaemonPath(dir), quietLogger())
			if _, err := os.Stat(selfupdate.DaemonPath(dir)); !os.IsNotExist(err) {
				t.Fatalf("unverified backup restored: %v", err)
			}
			status, err := selfupdate.ReadLauncherStatus(dir)
			if err != nil || status.Reason != "payload_missing" {
				t.Fatalf("status=%+v err=%v", status, err)
			}
		})
	}
	d := 5 * time.Second
	for i := 0; i < 20; i++ {
		d = nextMissingBackoff(d)
		if d > time.Minute {
			t.Fatal(d)
		}
	}
	if d != time.Minute {
		t.Fatal(d)
	}
}

func TestLBLegacyVersionCheck(t *testing.T) {
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(selfupdate.OldPath(dir), binary, 0755); err != nil {
		t.Fatal(err)
	}
	decideRollback(dir, selfupdate.DaemonPath(dir), quietLogger())
	if _, err := os.Stat(selfupdate.DaemonPath(dir)); err != nil {
		t.Fatal(err)
	}
	status, err := selfupdate.ReadLauncherStatus(dir)
	if err != nil || status.Evidence != "version_check" || status.Reason != "payload_vanished" {
		t.Fatalf("status=%+v err=%v", status, err)
	}
}

func TestLBLegacyVersionTimeout(t *testing.T) {
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(selfupdate.OldPath(dir), b, 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LB_TEST_SLOW", "1")
	start := time.Now()
	decideRollback(dir, selfupdate.DaemonPath(dir), quietLogger())
	if elapsed := time.Since(start); elapsed > 12*time.Second {
		t.Fatalf("version check exceeded bound: %v", elapsed)
	}
	if _, err := os.Stat(selfupdate.DaemonPath(dir)); !os.IsNotExist(err) {
		t.Fatalf("timed out backup restored: %v", err)
	}
}
