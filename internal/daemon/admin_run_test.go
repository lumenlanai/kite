//go:build linux

package daemon

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/lumenlanai/kite/wire"
)

const fakeAdminSudo = `#!/usr/bin/python3
import array
import fcntl
import os
import select
import signal
import sys
import termios
import time
import tty
def emit(b):
    os.write(1, b)
args = sys.argv[1:]
nonce, mode = args[args.index("kite-admin") + 1:][:2]
mark = b"\x1b]7799;kite-admin;" + nonce.encode() + b"\x07"
if "-n" in args[:2]:
    if mode == "trial_password":
        emit(b"sudo: a password is required\n")
        sys.exit(1)
    emit(mark + b"completed\n")
    sys.exit(0)
if mode in ("run_timeout", "no_prompt"):
    signal.signal(signal.SIGHUP, lambda *_: os._exit(1))
if mode == "no_hangup":
    signal.signal(signal.SIGHUP, signal.SIG_IGN)
if mode == "no_prompt":
    emit(b"waiting without prompt\n")
    select.select([1], [], [], 3)
    sys.exit(1)
if mode == "exclusive":
    value = array.array("i", [0])
    fcntl.ioctl(1, 0x80045440, value)
    emit(("exclusive=%s\n" % value[0]).encode())
if mode == "input_gate":
    emit(b"prelude\n")
    if select.select([1], [], [], 0.2)[0]:
        emit(os.read(1, 128))
original = termios.tcgetattr(1)
prompt = args[args.index("-p") + 1].replace("%p", os.environ["HOME"].split("/")[-1])
for attempt in range(3):
    settings = termios.tcgetattr(1)
    settings[3] &= ~(termios.ECHO | termios.ICANON | termios.ECHONL)
    termios.tcsetattr(1, termios.TCSANOW, settings)
    emit(prompt.encode())
    line = bytearray()
    while True:
        ch = os.read(1, 1)
        if ch in (b"\r", b"\n", b""):
            break
        line.extend(ch)
        emit(b"*")
    termios.tcsetattr(1, termios.TCSANOW, original)
    if line == b"pw":
        break
else:
    sys.exit(1)
if mode == "input_gate":
    emit(b"restored echo\n")
    time.sleep(0.2)
    tty.setraw(1, termios.TCSANOW)
    emit(mark)
    if select.select([1], [], [], 0.2)[0]:
        emit(os.read(1, 128))
else:
    emit(mark)
if mode in ("run_timeout", "no_hangup"):
    time.sleep(3)
    with open(os.path.join(os.path.dirname(sys.argv[0]), "completed"), "w"):
        pass
emit(b"completed\n")
`

type adminTestTimer struct {
	after time.Duration
	fire  func()
}

type adminDaemonFixture struct {
	t            *testing.T
	link         *RelayLink
	runner       *adminRunner
	frames       chan wire.Frame
	payloads     [][]byte
	timers       chan adminTestTimer
	start        wire.AdminRunStart
	stdout       []byte
	outputOffset int
	logs         *observer.ObservedLogs
}

func newAdminDaemonFixture(t *testing.T, mode string, trial bool) *adminDaemonFixture {
	t.Helper()
	f := &adminDaemonFixture{t: t, frames: make(chan wire.Frame, 128), timers: make(chan adminTestTimer, 32)}
	path := filepath.Join(t.TempDir(), "sudo-stub")
	user, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	stub := strings.Replace(fakeAdminSudo, "os.environ[\"HOME\"].split(\"/\")[-1]", "'"+user.Username+"'", 1)
	if err := os.WriteFile(path, []byte(stub), 0700); err != nil {
		t.Fatal(err)
	}
	tmpl := adminTemplate{
		name: "test_" + mode, platforms: []string{"linux"}, timeout: time.Second, initiators: adminAgent | adminWeb,
		script: `printf '%s' "$1"`, summary: map[string]string{"zh": "测试", "en": "Test"},
		noPasswordTrial: trial,
		derive: func(map[string]string) (adminDerived, error) {
			data, err := os.ReadFile(path)
			sum := sha256.Sum256(data)
			return adminDerived{positional: []string{mode, hex.EncodeToString(sum[:])}, positionalNames: []string{"mode", "stub_sha256"}}, err
		},
	}
	registerTestAdminTemplate(t, tmpl)
	core, logs := observer.New(zap.DebugLevel)
	f.logs = logs
	f.runner = newAdminRunner(&Config{AllowShell: true}, "test-boot", func(frame wire.Frame) {
		f.payloads = append(f.payloads, bytes.Clone(frame.Payload))
		f.frames <- frame
	})
	f.runner.sudoPath = path
	f.runner.inspect = func(*Config, string, string, string) wire.AdminRunAvailability {
		return wire.AdminRunAvailability{Available: true}
	}
	f.runner.afterFunc = func(delay time.Duration, fire func()) *time.Timer {
		if mode == "no_prompt" && delay == adminStopTimeout {
			return time.AfterFunc(0, fire)
		}
		f.timers <- adminTestTimer{after: delay, fire: fire}
		return time.NewTimer(time.Hour)
	}
	f.link = &RelayLink{admin: f.runner, log: zap.New(core)}
	f.runner.resync()
	t.Cleanup(f.runner.onLinkLost)
	request := wire.AdminRunRequest{Kind: "template", Template: tmpl.name}
	f.dispatch(wire.TypeAdminRunPrepare, wire.AdminRunPrepare{RunID: "adm_1234567890123456789012", Request: request, Initiator: "agent", Locale: "en"})
	var prepared wire.AdminRunPrepared
	if err := f.next(wire.TypeAdminRunPrepared).Decode(&prepared); err != nil {
		t.Fatal(err)
	}
	if prepared.NoPasswordTrial != trial || prepared.Fingerprint == "" {
		t.Fatalf("prepare: %+v", prepared)
	}
	f.start = wire.AdminRunStart{RunID: prepared.RunID, Request: request, Fingerprint: prepared.Fingerprint, Locale: "en", Mode: "interactive"}
	if trial {
		f.start.Mode = "trial"
	}
	return f
}

func (f *adminDaemonFixture) dispatch(kind wire.Type, payload any) wire.Frame {
	f.t.Helper()
	frame, err := wire.NewFrame(kind, payload)
	if err != nil {
		f.t.Fatal(err)
	}
	f.link.dispatch(frame)
	return frame
}

func (f *adminDaemonFixture) next(kind wire.Type) wire.Frame {
	f.t.Helper()
	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()
	for {
		select {
		case frame := <-f.frames:
			if frame.Type == wire.TypeAdminOutput {
				var out wire.AdminOutput
				if err := frame.Decode(&out); err != nil {
					f.t.Fatal(err)
				}
				data, err := base64.StdEncoding.DecodeString(out.DataB64)
				if err != nil {
					f.t.Fatal(err)
				}
				f.stdout = append(f.stdout, data...)
			}
			if frame.Type == kind {
				return frame
			}
			if frame.Type == wire.TypeAdminRunState {
				f.t.Fatalf("unexpected state while waiting for %s: %s", kind, frame.Payload)
			}
		case <-timeout.C:
			f.t.Fatalf("timed out waiting for %s; output=%q", kind, f.stdout)
		}
	}
}

func (f *adminDaemonFixture) state(want wire.AdminRunStateName) wire.AdminRunState {
	f.t.Helper()
	var ev wire.AdminRunState
	if err := f.next(wire.TypeAdminRunState).Decode(&ev); err != nil || ev.State != want {
		f.t.Fatalf("state = %+v, want %s (%v)", ev, want, err)
	}
	return ev
}

func (f *adminDaemonFixture) output(want string) {
	f.t.Helper()
	for {
		if index := bytes.Index(f.stdout[f.outputOffset:], []byte(want)); index >= 0 {
			f.outputOffset += index + len(want)
			return
		}
		f.next(wire.TypeAdminOutput)
	}
}

func (f *adminDaemonFixture) input(data string) wire.Frame {
	return f.dispatch(wire.TypeAdminInput, wire.AdminInput{RunID: f.start.RunID, DataB64: base64.StdEncoding.EncodeToString([]byte(data))})
}

func (f *adminDaemonFixture) fire(delay time.Duration) {
	f.t.Helper()
	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()
	for {
		select {
		case timer := <-f.timers:
			if timer.after == delay {
				timer.fire()
				return
			}
		case <-timeout.C:
			f.t.Fatalf("timer %s was not armed", delay)
		}
	}
}

func TestAdminRunLifecycle(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		f := newAdminDaemonFixture(t, "success", false)
		f.dispatch(wire.TypeAdminRunStart, f.start)
		f.state(wire.AdminRunAwaitingPassword)
		f.output("on this computer:")
		f.input("pw\r")
		f.state(wire.AdminRunRunning)
		f.runner.mu.Lock()
		proc := f.runner.active
		f.runner.mu.Unlock()
		done := f.state(wire.AdminRunSucceeded)
		select {
		case <-proc.done:
		default:
			t.Fatal("a normal exit left the terminal writer running")
		}
		if done.ExitCode == nil || *done.ExitCode != 0 || !strings.Contains(done.OutputTail, "completed") ||
			strings.Contains(done.OutputTail, "*") || bytes.Contains(f.stdout, []byte("7799;kite-admin;")) {
			t.Fatalf("completion = %+v; output %q", done, f.stdout)
		}
	})
	t.Run("blocked_writer", func(t *testing.T) {
		f := newAdminDaemonFixture(t, "success", false)
		f.dispatch(wire.TypeAdminRunStart, f.start)
		f.state(wire.AdminRunAwaitingPassword)
		f.output("on this computer:")
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = reader.Close(); _ = writer.Close() })
		_ = writer.SetWriteDeadline(time.Now().Add(50 * time.Millisecond))
		for err == nil { // fill the pipe: the terminal has stopped reading
			_, err = writer.Write(make([]byte, 1<<16))
		}
		_ = writer.SetWriteDeadline(time.Time{})
		f.runner.mu.Lock()
		f.runner.active.in = writer
		queue := f.runner.active.inputQ
		f.runner.mu.Unlock()
		dispatched := make(chan struct{})
		go func() { f.input("p"); f.input("w"); close(dispatched) }()
		select {
		case <-dispatched:
		case <-time.After(time.Second):
			t.Fatal("a terminal that stopped reading blocked the link reader, so pings would go unanswered")
		}
		_ = reader.Close() // the blocked write now fails
		// The stub keeps waiting for its password, so the stop is settled by the stop timer.
		f.fire(adminStopTimeout)
		if failed := f.state(wire.AdminRunFailed); failed.Reason != "input_write" || len(queue) != 0 {
			t.Fatalf("write failure outcome = %+v, %d keystrokes left queued", failed, len(queue))
		}
	})
	t.Run("wrong_password", func(t *testing.T) {
		f := newAdminDaemonFixture(t, "wrong_password", false)
		f.dispatch(wire.TypeAdminRunStart, f.start)
		f.state(wire.AdminRunAwaitingPassword)
		for range 3 {
			f.output("on this computer:")
			f.input("no\r")
		}
		if done := f.state(wire.AdminRunAuthFailed); done.OutputTail != "" {
			t.Fatalf("authentication output tail = %q", done.OutputTail)
		}
	})
	t.Run("no_prompt", func(t *testing.T) {
		f := newAdminDaemonFixture(t, "no_prompt", false)
		f.dispatch(wire.TypeAdminRunStart, f.start)
		f.state(wire.AdminRunAwaitingPassword)
		f.output("waiting without prompt")
		f.fire(adminPasswordTimeout)
		if done := f.state(wire.AdminRunTimeout); done.Phase != "password" || done.Reason != "no_prompt" || done.OutputTail != "" {
			t.Fatalf("password timeout = %+v", done)
		}
	})
	t.Run("input_gate", func(t *testing.T) {
		root := t.TempDir()
		t.Setenv("HOME", filepath.Join(root, "home"))
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
		t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
		t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
		t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
		t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(root, "daemon.env"))
		f := newAdminDaemonFixture(t, "input_gate", false)
		f.dispatch(wire.TypeAdminRunStart, f.start)
		f.state(wire.AdminRunAwaitingPassword)
		for _, step := range []struct{ prompt, input string }{
			{"prelude", "sentinel-before\r"},
			{"on this computer:", "pw\rsentinel-after\r"},
			{"restored echo", "sentinel-between\r"},
		} {
			f.output(step.prompt)
			frame := f.input(step.input)
			// C3-2 派发结束即清零按键缓冲。
			if bytes.Count(frame.Payload, []byte{0}) != len(frame.Payload) {
				t.Error("administrator input frame payload was not cleared")
			}
		}
		f.state(wire.AdminRunRunning)
		done := f.state(wire.AdminRunSucceeded)
		check := func(label string, data []byte) {
			for _, value := range []string{"sentinel-before", "sentinel-after", "sentinel-between"} {
				encoded := base64.StdEncoding.EncodeToString([]byte(value))
				if bytes.Contains(data, []byte(value)) || bytes.Contains(data, []byte(encoded)) {
					t.Errorf("sensitive input in %s", label)
				}
			}
		}
		logs, err := json.Marshal(f.logs.All())
		if err != nil {
			t.Fatal(err)
		}
		// adminRunner 持有同一把锁时调用 emit。
		f.runner.mu.Lock()
		for _, payload := range f.payloads {
			check("outgoing administrator frame", payload) // C3-2 所有出站帧
		}
		f.runner.mu.Unlock()
		check("terminal output", f.stdout)                     // C3-2 终端输出
		check("terminal output tail", []byte(done.OutputTail)) // C3-2 终端快照
		check("daemon logs", logs)                             // C3 daemon 日志
		if err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
			if err != nil || !entry.Type().IsRegular() {
				return err
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			check(path, data) // C3-2 实际的 daemon 配置、缓存和数据目录
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("slave_exclusive", func(t *testing.T) {
		f := newAdminDaemonFixture(t, "exclusive", false)
		f.dispatch(wire.TypeAdminRunStart, f.start)
		f.state(wire.AdminRunAwaitingPassword)
		f.output("exclusive=1")
		f.runner.mu.Lock()
		master := f.runner.active.master.Name()
		f.runner.mu.Unlock()
		fds, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Fatal(err)
		}
		for _, fd := range fds {
			path, err := os.Readlink(filepath.Join("/proc/self/fd", fd.Name()))
			if err == nil && strings.HasPrefix(path, "/dev/pts/") && path != master {
				t.Fatalf("retained slave fd: %s", path)
			}
		}
		f.output("on this computer:")
		f.input("pw\r")
		f.state(wire.AdminRunRunning)
		f.state(wire.AdminRunSucceeded)
	})
	t.Run("fingerprint", func(t *testing.T) {
		f := newAdminDaemonFixture(t, "fingerprint", false)
		restarted := newAdminRunner(f.runner.cfg, "restarted-boot", f.runner.emit)
		restarted.inspect, restarted.sudoPath, restarted.afterFunc = f.runner.inspect, f.runner.sudoPath, f.runner.afterFunc
		restarted.resync()
		f.link.admin = restarted
		f.dispatch(wire.TypeAdminRunStart, f.start)
		f.state(wire.AdminRunAwaitingPassword)
		f.dispatch(wire.TypeAdminRunCancel, wire.AdminRunCancel{RunID: f.start.RunID, Reason: "closed"})
		f.state(wire.AdminRunCancelled)
		if err := os.WriteFile(restarted.sudoPath, []byte("#!/bin/sh\nexit 42\n"), 0700); err != nil {
			t.Fatal(err)
		}
		f.dispatch(wire.TypeAdminRunStart, f.start)
		f.state(wire.AdminRunStale)
	})
	t.Run("trial", func(t *testing.T) {
		success := newAdminDaemonFixture(t, "trial_success", true)
		success.dispatch(wire.TypeAdminRunStart, success.start)
		success.state(wire.AdminRunRunning)
		success.state(wire.AdminRunSucceeded)
		prompt := newAdminDaemonFixture(t, "trial_password", true)
		prompt.dispatch(wire.TypeAdminRunStart, prompt.start)
		prompt.state(wire.AdminRunNeedsPassword)
	})
	t.Run("timeouts", func(t *testing.T) {
		for _, mode := range []string{"run_timeout", "no_hangup"} {
			f := newAdminDaemonFixture(t, mode, false)
			f.dispatch(wire.TypeAdminRunStart, f.start)
			f.state(wire.AdminRunAwaitingPassword)
			f.output("on this computer:")
			f.input("pw\r")
			f.state(wire.AdminRunRunning)
			f.fire(time.Second)
			if mode == "no_hangup" {
				f.fire(adminStopTimeout)
			}
			done := f.state(wire.AdminRunTimeout)
			if done.Phase != "run" || done.ExitConfirmed == nil || *done.ExitConfirmed != (mode == "run_timeout") {
				t.Fatalf("%s: timeout = %+v", mode, done)
			}
			if mode == "run_timeout" {
				_, err := os.Stat(filepath.Join(filepath.Dir(f.runner.sudoPath), "completed"))
				if !os.IsNotExist(err) {
					t.Fatalf("administrator process reached normal completion after timeout: %v", err)
				}
			}
		}
		f := newAdminDaemonFixture(t, "disconnect", false)
		f.dispatch(wire.TypeAdminRunStart, f.start)
		f.state(wire.AdminRunAwaitingPassword)
		f.dispatch(wire.TypeAdminRunPrepare, wire.AdminRunPrepare{RunID: "adm_abcdefghijklmnopqrstuv", Request: f.start.Request, Initiator: "web"})
		if busy := f.state(wire.AdminRunFailed); busy.Reason != "daemon_busy" {
			t.Fatalf("concurrent prepare = %+v", busy)
		}
		f.runner.onLinkLost()
		f.runner.mu.Lock()
		p := f.runner.active
		f.runner.mu.Unlock()
		if p != nil {
			select {
			case <-p.done:
			default:
				t.Fatal("disconnect did not close the password terminal")
			}
		}
		f.runner.resync()
		if p != nil {
			f.state(wire.AdminRunAwaitingPassword)
		}
		f.state(wire.AdminRunCancelled)
	})
}
