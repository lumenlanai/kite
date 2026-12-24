package daemon

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"go.uber.org/zap"
	"golang.org/x/sys/unix"

	"github.com/lumenlanai/kite/wire"
)

// 在真实的锁页限额下走生产建链入口。限额作用于整个进程，所以每行起一个子进程。
func TestContainerGatewayMemoryLimits(t *testing.T) {
	const off, noGuard = wire.SecretErrUnavailable, "guard_unavailable"
	rows := []struct {
		name      string
		container bool
		limit     uint64
		lockedKB  int
		reason    string               // 运行时密钥不可用原因
		delivery  wire.SecretErrorCode // 密钥交付不可用原因
	}{
		{"A_container_64K", true, 65536, 48, "", off},
		{"B_container_32K", true, 32768, 32, noGuard, off},
		{"C_container_16K", true, 16384, 0, noGuard, off},
		{"D_desktop_64K", false, 65536, 0, noGuard, off},
		{"E_desktop_512K", false, 524288, 512, "", ""},
	}
	child := os.Getenv("KITE_TEST_MEMLOCK_ROW")
	if child == "" {
		for i, row := range rows {
			t.Run(row.name, func(t *testing.T) {
				home := t.TempDir()
				cmd := exec.Command(os.Args[0], "-test.run=^TestContainerGatewayMemoryLimits$", "-test.v", "-test.timeout=2m")
				cmd.Env = append(os.Environ(), "KITE_TEST_MEMLOCK_ROW="+strconv.Itoa(i), "HOME="+home, "XDG_CONFIG_HOME="+home,
					"XDG_STATE_HOME="+home, "XDG_CACHE_HOME="+home, "XDG_DATA_HOME="+home, "KITE_DAEMON_CRED_STORE=file")
				out, err := cmd.CombinedOutput()
				if err != nil || !bytes.Contains(out, []byte("memlock row finished")) {
					t.Fatalf("child failed: %v\n%s", err, out)
				}
			})
		}
		return
	}
	index, err := strconv.Atoi(child)
	if err != nil {
		t.Fatal(err)
	}
	row := rows[index]
	defer fmt.Println("memlock row finished")
	limitLockedMemory(t, row.limit)
	var want atomic.Value
	var calls atomic.Int64
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+want.Load().(string) {
			t.Error("upstream did not receive the current ticket")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	link := NewRelayLinkWithProbe(ctx, &Config{MachineID: "m-memlock", RelayURL: "ws://127.0.0.1:1/v1/daemon/connect",
		ContainerMode: row.container, ContainerChannel: "platform", ContainerID: "dc_memlock", Agents: []string{"deepseek-harness"}},
		zap.NewNop(), func(context.Context, []string, agentDiscoveryFunc) []wire.AgentInfo { return nil })
	sent := make(chan linkItem, 64)
	link.mu.Lock()
	link.send = sent
	link.mu.Unlock()
	_, _, delivery := (daemonPluginHost{link}).SecretGuard()
	if got := link.runtimeKeys.machineReason; got != row.reason || delivery != row.delivery {
		t.Errorf("runtime reason=%q delivery=%q, want %q %q", got, delivery, row.reason, row.delivery)
	}
	status, err := os.ReadFile("/proc/self/status")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, _ := strings.Cut(string(status), "VmLck:")
	line, _, _ := strings.Cut(rest, "\n")
	if got := strings.Join(strings.Fields(line), " "); got != fmt.Sprintf("%d kB", row.lockedKB) {
		t.Errorf("VmLck=%q, want %d kB", got, row.lockedKB)
	}
	if !row.container {
		return
	}
	apply := func(i, size int) string {
		raw := make([]byte, size)
		_, _ = rand.Read(raw)
		ticket := base64.RawURLEncoding.EncodeToString(raw)[:size]
		want.Store(ticket)
		frame, err := wire.NewFrame(wire.TypeContainerModelTicket, wire.ContainerModelTicket{ContainerID: "dc_memlock",
			Ticket: ticket, BaseURL: upstream.URL, ExpiresAt: time.Now().Add(4*time.Minute).UnixMilli() + int64(i)})
		if err != nil {
			t.Fatal(err)
		}
		link.dispatch(frame)
		return ticket
	}
	rejections := func() (events []string) {
		for len(sent) > 0 {
			item := <-sent
			var event wire.ContainerGatewayEvent
			if item.Type == wire.TypeContainerGatewayEvent && item.Decode(&event) == nil {
				events = append(events, event.Event)
			}
		}
		return events
	}
	environment := func() runtimeKeyResult {
		return link.runtimeKeys.EnvFor(ctx, "deepseek-harness", nil, spawnACP)
	}
	if row.reason != "" {
		apply(0, 900)
		if got := rejections(); len(got) != 1 || got[0] != "ticket_rejected:gateway_start_failed" {
			t.Fatalf("events=%v, want one gateway_start_failed", got)
		}
		if got := environment(); got.Code != "container_channel_unavailable" || calls.Load() != 0 {
			t.Fatalf("code=%q upstream calls=%d", got.Code, calls.Load())
		}
		return
	}
	var ticket string
	for i, size := range []int{700, 900, 4096, 4096, 1200} {
		ticket = apply(i, size)
		if got := rejections(); len(got) != 0 {
			t.Fatalf("ticket %d (%d bytes) rejected: %v", i, size, got)
		}
		env := environment()
		if env.Code != "" || len(env.Env) != 2 {
			t.Fatalf("ticket %d: environment code=%q", i, env.Code)
		}
		link.runtimeKeys.gateway.Load().client = upstream.Client()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost,
			strings.TrimPrefix(env.Env[1], "DEEPSEEK_BASE_URL=")+"/chat/completions", strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+strings.TrimPrefix(env.Env[0], "DEEPSEEK_API_KEY="))
		response, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if response.StatusCode != http.StatusNoContent || calls.Load() != int64(i+1) {
			t.Fatalf("ticket %d: HTTP %d, upstream calls=%d", i, response.StatusCode, calls.Load())
		}
	}
	for _, value := range []string{ticket, base64.StdEncoding.EncodeToString([]byte(ticket))} {
		var output bytes.Buffer
		stream := newRuntimeGuardWriter(&output)
		_, _ = stream.Write([]byte("before " + value[:len(value)/2]))
		_, _ = stream.Write([]byte(value[len(value)/2:] + " after"))
		stream.Close()
		if strings.Contains(output.String(), value[:96]) || strings.Contains(output.String(), value[len(value)-96:]) {
			t.Error("ticket reached the output stream unmasked")
		}
	}
}

// limitLockedMemory 让限额对本进程真正生效：CAP_IPC_LOCK 会绕过限额，有它就先去掉并重新执行自己。
func limitLockedMemory(t *testing.T, limit uint64) {
	t.Helper()
	header := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var caps [2]unix.CapUserData
	if err := unix.Capget(&header, &caps[0]); err != nil {
		t.Fatal(err)
	}
	const bit = uint32(1) << unix.CAP_IPC_LOCK
	if caps[0].Effective&bit != 0 {
		if os.Getenv("KITE_TEST_MEMLOCK_DROPPED") != "" {
			t.Fatal("CAP_IPC_LOCK survived re-exec")
		}
		runtime.LockOSThread()
		// 没有 CAP_SETPCAP 时收不了边界集；是否去干净由重新执行后的检查决定。
		_ = unix.Prctl(unix.PR_CAPBSET_DROP, unix.CAP_IPC_LOCK, 0, 0, 0)
		_ = unix.Prctl(unix.PR_CAP_AMBIENT, unix.PR_CAP_AMBIENT_LOWER, unix.CAP_IPC_LOCK, 0, 0)
		caps[0].Effective &^= bit
		caps[0].Permitted &^= bit
		caps[0].Inheritable &^= bit
		if err := unix.Capset(&header, &caps[0]); err != nil {
			t.Fatal(err)
		}
		t.Fatal(syscall.Exec("/proc/self/exe", os.Args, append(os.Environ(), "KITE_TEST_MEMLOCK_DROPPED=1")))
	}
	if err := unix.Setrlimit(unix.RLIMIT_MEMLOCK, &unix.Rlimit{Cur: limit, Max: limit}); err != nil {
		t.Fatalf("cannot set RLIMIT_MEMLOCK to %d: %v", limit, err)
	}
	probe, err := unix.Mmap(-1, 0, int(limit)+os.Getpagesize(), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_ANON|unix.MAP_PRIVATE)
	if err != nil {
		t.Fatal(err)
	}
	locked := unix.Mlock(probe)
	if err := unix.Munmap(probe); err != nil {
		t.Fatal(err)
	}
	if locked == nil {
		t.Fatal("RLIMIT_MEMLOCK is not enforced in this process")
	}
}
