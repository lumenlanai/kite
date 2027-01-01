package relay

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/lumenlanai/kite/relay/schedule"
)

// 内存占用要能从指标里读出来；接近上限时留一条只有合计数的日志，并且限频。
func TestMemoryUseIsVisibleAndNearLimitIsLogged(t *testing.T) {
	a := newTestApp()
	core, logs := observer.New(zap.WarnLevel)
	a.log = zap.New(core)
	seedOwnedMachine(a, "u-screen", "m-screen", "s-screen")
	if err := a.sessions.SetTermSnapshot("s-screen", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("$ ls\r\n", 500))), 1); err != nil {
		t.Fatal(err)
	}
	if ended, _, err := a.sessions.DoneDurable("s-screen", "completed", true); err != nil || !ended {
		t.Fatalf("end session = %t, %v", ended, err)
	}

	m := newMetrics()
	m.reg.MustRegister(newAppCollector(a))
	families, err := m.reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	gauge := func(name, kind string) float64 {
		t.Helper()
		for _, family := range families {
			if family.GetName() != name {
				continue
			}
			for _, metric := range family.GetMetric() {
				if labels := metric.GetLabel(); kind == "" || len(labels) == 1 && labels[0].GetValue() == kind {
					return metric.GetGauge().GetValue()
				}
			}
		}
		t.Fatalf("metric %s{kind=%q} is missing", name, kind)
		return 0
	}
	// 3000 字节的画面按 base64 存放，占 4000 字节。
	if bytes, sessions := gauge("kite_relay_held_bytes", "screens"), gauge("kite_relay_held_items", "screens"); bytes != 4000 || sessions != 1 {
		t.Errorf("screens = %v bytes in %v sessions, want 4000 in 1", bytes, sessions)
	}
	for _, name := range []string{"go_memstats_heap_inuse_bytes", "process_resident_memory_bytes"} {
		if gauge(name, "") <= 0 {
			t.Errorf("%s is not reported", name)
		}
	}

	scheduled := 0
	for _, spec := range newRelaySchedule(a, nil).Snapshot() {
		if spec.Name == "relay.memory.watch" {
			scheduled++
		}
	}
	if scheduled != 1 {
		t.Fatalf("memory watch is scheduled %d times, want 1", scheduled)
	}
	_, run := memoryWatchJob(a)
	check := func(step string, limit int64, want schedule.Outcome, wantLogs int) {
		t.Helper()
		a.memoryWatch.limit = limit
		got, err := run(t.Context())
		near := logs.FilterMessageSnippet("内存接近上限").All()
		if err != nil || got != want || len(near) != wantLogs {
			t.Fatalf("%s: outcome=%v err=%v logs=%d, want %v and %d", step, got, err, len(near), want, wantLogs)
		}
	}
	check("plenty left", 1<<50, schedule.Idle, 0)
	check("near limit", 1<<20, schedule.Worked, 1)
	check("still near", 1<<20, schedule.Idle, 1)
	a.memoryWatch.warnedAt = time.Now().Add(-6 * time.Minute)
	check("near again later", 1<<20, schedule.Worked, 2)

	entry := logs.FilterMessageSnippet("内存接近上限").All()[0]
	fields := entry.ContextMap()
	if fields["screensBytes"] != int64(4000) || fields["limitBytes"] != int64(1<<20) || fields["usedBytes"].(int64) <= 1<<20 {
		t.Errorf("log fields = %v", fields)
	}
	if text := fmt.Sprint(fields); strings.Contains(text, "s-screen") || strings.Contains(text, "u-screen") {
		t.Errorf("log names a session or user: %s", text)
	}
}
