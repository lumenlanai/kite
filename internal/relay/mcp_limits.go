package relay

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

type mcpLimitValues wire.MCPLimitValues

type mcpLimitRange struct {
	Min int `json:"min"`
	Max int `json:"max"`
}

var mcpLimitRanges = map[string]mcpLimitRange{
	"maxUserServices":    {1, 1000},
	"bindingCallsPerMin": {1, 100000},
	"userCallsPerMin":    {1, 100000},
	"userCallsPerDay":    {1, 10000000},
}

type mcpLimitPatch struct {
	MaxUserServices    *int `json:"maxUserServices"`
	BindingCallsPerMin *int `json:"bindingCallsPerMin"`
	UserCallsPerMin    *int `json:"userCallsPerMin"`
	UserCallsPerDay    *int `json:"userCallsPerDay"`
}

func (p mcpLimitPatch) merge(v mcpLimitValues, complete bool) (mcpLimitValues, error) {
	for _, item := range []struct {
		field   string
		in, out *int
	}{
		{"maxUserServices", p.MaxUserServices, &v.MaxUserServices},
		{"bindingCallsPerMin", p.BindingCallsPerMin, &v.BindingCallsPerMin},
		{"userCallsPerMin", p.UserCallsPerMin, &v.UserCallsPerMin},
		{"userCallsPerDay", p.UserCallsPerDay, &v.UserCallsPerDay},
	} {
		if item.in == nil {
			if complete {
				return v, mcpFailure("mcp_input_invalid", item.field)
			}
			continue
		}
		r := mcpLimitRanges[item.field]
		if *item.in != 0 && (*item.in < r.Min || *item.in > r.Max) {
			return v, mcpFailure("mcp_input_invalid", item.field)
		}
		*item.out = *item.in
	}
	return v, nil
}

type mcpLimitRequest struct {
	Version *int64        `json:"version"`
	Values  mcpLimitPatch `json:"values"`
}

func mcpLimitInputError(err error) error {
	var wrongType *json.UnmarshalTypeError
	if errors.As(err, &wrongType) {
		field := strings.TrimPrefix(wrongType.Field, "values.")
		return mcpFailure("mcp_input_invalid", field)
	}
	return mcpFailure("mcp_input_invalid", "values")
}

type mcpLimitsChange struct {
	Version int64          `json:"version"`
	Values  mcpLimitValues `json:"values"`
}

const mcpLimitsSelect = `SELECT max_user_services, binding_calls_per_min, user_calls_per_min, user_calls_per_day,
	version, updated_by, updated_at_ms FROM mcp_limit_settings WHERE id=1`

func scanMCPLimits(row *sql.Row) (v mcpLimitValues, version int64, by string, at int64, err error) {
	err = row.Scan(&v.MaxUserServices, &v.BindingCallsPerMin, &v.UserCallsPerMin, &v.UserCallsPerDay, &version, &by, &at)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return
}

func (s mcpStore) limits(ctx context.Context) (mcpLimitValues, int64, string, int64, error) {
	return scanMCPLimits(s.db.QueryRowContext(ctx, mcpLimitsSelect))
}

func (a *App) lockUserMCPServices(ctx context.Context, member string) (func(), error) {
	unlock, err := a.mcp.registrationLocks.LockCtx(ctx, "personal-limit|"+member)
	if err != nil {
		return nil, mcpFailure("mcp_quota_unavailable", "")
	}
	conn, err := a.mcp.store.db.Conn(ctx)
	if err != nil {
		unlock()
		return nil, mcpFailure("mcp_quota_unavailable", "")
	}
	sum := sha256.Sum256([]byte(member))
	name := "kite_mcpsvc_" + hex.EncodeToString(sum[:20])
	var got sql.NullInt64
	if err := conn.QueryRowContext(ctx, `SELECT GET_LOCK(?, 10)`, name).Scan(&got); err != nil || got.Int64 != 1 {
		discardConn(conn)
		unlock()
		return nil, mcpFailure("mcp_quota_unavailable", "")
	}
	return func() {
		defer unlock()
		rctx, cancel := context.WithTimeout(context.Background(), actionLockReleaseTimeout)
		defer cancel()
		var released sql.NullInt64
		if err := conn.QueryRowContext(rctx, `SELECT RELEASE_LOCK(?)`, name).Scan(&released); err != nil || released.Int64 != 1 {
			discardConn(conn)
		} else {
			_ = conn.Close()
		}
	}, nil
}

func (s mcpStore) countUserServices(ctx context.Context, member string) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM mcp_services WHERE scope='user' AND scope_id=?`, member).Scan(&count)
	return count, err
}

func (a *App) mcpLimitsView(ctx context.Context, actor string) (MCPLimitsView, error) {
	if !a.hasRole(actor, RoleSystemAdmin) {
		return MCPLimitsView{}, mcpFailure("mcp_scope_forbidden", "")
	}
	v, version, by, at, err := a.mcp.store.limits(ctx)
	if err != nil {
		return MCPLimitsView{}, mcpFailure("mcp_quota_unavailable", "")
	}
	return a.limitsView(v, version, by, at), nil
}

func (a *App) limitsView(v mcpLimitValues, version int64, by string, at int64) MCPLimitsView {
	res := a.mcp.resources()
	view := MCPLimitsView{
		Version: version, Values: wire.MCPLimitValues(v), UpdatedBy: by, UpdatedAt: at,
		Recommended: wire.MCPLimitValues(mcpLimitRecommendation(res)),
		Basis:       mcpLimitBasis{MilliCores: res.MilliCores, CPUFrom: res.CPUFrom, Estimated: true},
		Ranges:      mcpLimitRanges,
	}
	if res.MemKnown {
		view.Basis.MemoryMiB = &res.MemMiB
	}
	return view
}

func (a *App) setMCPLimits(ctx context.Context, actor, via string, version int64, v mcpLimitValues) (MCPLimitsView, error) {
	if !a.hasRole(actor, RoleSystemAdmin) {
		return MCPLimitsView{}, mcpFailure("mcp_scope_forbidden", "")
	}
	before, current, by, at, err := a.mcp.store.limits(ctx)
	if err != nil {
		return MCPLimitsView{}, mcpFailure("mcp_quota_unavailable", "")
	}
	if before == v && via == "web" {
		return a.limitsView(before, current, by, at), nil
	}
	if current != version {
		return MCPLimitsView{}, mcpFailure("mcp_limits_stale", "")
	}
	at = mcpNow()
	if err := a.mcp.quota.saveLimits(ctx, actor, at, version, before, v); err != nil {
		return MCPLimitsView{}, err
	}
	oldLimits, newLimits := before.quotaLimits(), v.quotaLimits()
	for i, w := range mcpQuotaWindows {
		if oldLimits[i] != 0 && newLimits[i] == 0 {
			if err := a.mcp.quota.resetDisabled(ctx, w); err != nil {
				zap.L().Warn("MCP disabled counter cleanup failed", zap.String("window", w.name), zap.Error(err))
			}
		}
	}
	if a.audit != nil {
		detail, _ := json.Marshal(map[string]any{"via": via, "before": before, "after": v})
		a.audit.Log(AuditEntry{At: time.Now().UTC(), Kind: "mcp.limits.set", Actor: actor, Result: "ok", Detail: string(detail)})
	}
	if via == "web" {
		return a.limitsView(v, version+1, actor, at), nil
	}
	return MCPLimitsView{}, nil
}

func (q *mcpQuota) saveLimits(ctx context.Context, actor string, at, version int64, before, next mcpLimitValues) error {
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return mcpFailure("mcp_quota_unavailable", "")
	}
	defer func() { _ = tx.Rollback() }()
	args := []any{next.MaxUserServices, next.BindingCallsPerMin, next.UserCallsPerMin, next.UserCallsPerDay, actor, at}
	if version == 0 {
		_, err = tx.ExecContext(ctx, `INSERT INTO mcp_limit_settings (id, version, max_user_services, binding_calls_per_min,
			user_calls_per_min, user_calls_per_day, updated_by, updated_at_ms) VALUES (1,1,?,?,?,?,?,?)`, args...)
		if mcpDuplicate(err) {
			return mcpFailure("mcp_limits_stale", "")
		}
	} else {
		var result sql.Result
		result, err = tx.ExecContext(ctx, `UPDATE mcp_limit_settings SET max_user_services=?, binding_calls_per_min=?,
			user_calls_per_min=?, user_calls_per_day=?, updated_by=?, updated_at_ms=?, version=version+1 WHERE id=1 AND version=?`,
			append(args, version)...)
		if err == nil {
			var rows int64
			rows, err = result.RowsAffected()
			if err == nil && rows == 0 {
				return mcpFailure("mcp_limits_stale", "")
			}
		}
	}
	if err != nil {
		return mcpFailure("mcp_quota_unavailable", "")
	}
	oldLimits, newLimits := before.quotaLimits(), next.quotaLimits()
	for i, w := range mcpQuotaWindows {
		if oldLimits[i] == 0 && newLimits[i] != 0 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM mcp_call_counters WHERE `+w.condition); err != nil {
				return mcpFailure("mcp_quota_unavailable", "")
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return mcpFailure("mcp_quota_unavailable", "")
	}
	return nil
}

type hostResources struct {
	MilliCores int64
	CPUFrom    string
	MemMiB     int64
	MemKnown   bool
}

var mcpLimitAssumptions = struct {
	CPUShare, MemShare, BindingShare, AssembliesPerCore               float64
	CallCPU, CallDuration                                             time.Duration
	CallMem, CatalogWorst, HeavyUsers, DayMinutes, ServicesMemUnknown int
	Clamp                                                             [4][2]int
	NiceTiers                                                         [3][2]int
}{
	CPUShare: .25, MemShare: .10, BindingShare: .5, AssembliesPerCore: 2,
	CallCPU: 20 * time.Millisecond, CallDuration: 3 * time.Second, CallMem: 3 * mcpReplyLimit,
	CatalogWorst: mcpCatalogLimit * (mcpToolSchemaLimit + 4*(mcpToolDescRunes+mcpToolTitleRunes)),
	HeavyUsers:   10, DayMinutes: 120, ServicesMemUnknown: 20,
	Clamp:     [4][2]int{{10, 50}, {20, 500}, {30, 1000}, {1000, 200000}},
	NiceTiers: [3][2]int{{100, 10}, {1000, 50}, {math.MaxInt, 500}},
}

func mcpLimitRecommendation(res hostResources) mcpLimitValues {
	a := mcpLimitAssumptions
	cores := float64(max(1, res.MilliCores)) / 1000
	throughput := cores * a.CPUShare * float64(time.Minute) / float64(a.CallCPU)
	services := a.ServicesMemUnknown
	if res.MemKnown {
		memory := float64(res.MemMiB) * float64(1<<20) * a.MemShare
		throughput = min(throughput, memory/float64(a.CallMem)*float64(time.Minute)/float64(a.CallDuration))
		services = niceMCPLimit(memory/(a.AssembliesPerCore*cores*float64(a.CatalogWorst)), a.Clamp[0])
	}
	minute := niceMCPLimit(throughput/float64(a.HeavyUsers), a.Clamp[2])
	return mcpLimitValues{
		MaxUserServices:    services,
		BindingCallsPerMin: niceMCPLimit(float64(minute)*a.BindingShare, a.Clamp[1]),
		UserCallsPerMin:    minute,
		UserCallsPerDay:    niceMCPLimit(float64(minute)*float64(a.DayMinutes), a.Clamp[3]),
	}
}

func niceMCPLimit(x float64, bounds [2]int) int {
	n := int(min(x, float64(bounds[1])))
	for _, tier := range mcpLimitAssumptions.NiceTiers {
		if n < tier[0] {
			return max(bounds[0], n-n%tier[1])
		}
	}
	return bounds[1]
}

func readHostResources() hostResources {
	res := hostResources{MilliCores: int64(runtime.GOMAXPROCS(0)) * 1000, CPUFrom: "runtime"}
	groups, _ := os.ReadFile("/proc/self/cgroup")
	for _, line := range strings.Split(string(groups), "\n") {
		fields := strings.SplitN(line, ":", 3)
		if len(fields) != 3 {
			continue
		}
		controllers := "," + fields[1] + ","
		switch {
		case fields[0] == "0" && fields[1] == "":
			res.readCPU("/sys/fs/cgroup", fields[2], true)
			res.readMemory("/sys/fs/cgroup", fields[2], "memory.max", math.MaxInt64)
		case strings.Contains(controllers, ",cpu,"):
			if !res.readCPU("/sys/fs/cgroup/cpu,cpuacct", fields[2], false) {
				res.readCPU("/sys/fs/cgroup/cpu", fields[2], false)
			}
		}
		if strings.Contains(controllers, ",memory,") {
			res.readMemory("/sys/fs/cgroup/memory", fields[2], "memory.limit_in_bytes", 1<<60)
		}
	}
	meminfo, _ := os.ReadFile("/proc/meminfo")
	for _, line := range strings.Split(string(meminfo), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 && fields[0] == "MemTotal:" && fields[2] == "kB" {
			if kib, err := strconv.ParseInt(fields[1], 10, 64); err == nil && kib > 0 {
				res.limitMemory(kib / 1024)
			}
			break
		}
	}
	if limit := debug.SetMemoryLimit(-1); limit < math.MaxInt64 {
		res.limitMemory(limit / (1 << 20))
	}
	return res
}

func cgroupDirs(root, group string) []string {
	dir := filepath.Join(root, filepath.Clean("/"+group))
	if _, err := os.Stat(dir); err != nil {
		return []string{root}
	}
	var dirs []string
	for {
		dirs = append(dirs, dir)
		if dir == root {
			return dirs
		}
		dir = filepath.Dir(dir)
	}
}

func (r *hostResources) readCPU(root, group string, v2 bool) bool {
	var read bool
	quota := int64(math.MaxInt64)
	for _, dir := range cgroupDirs(root, group) {
		var q, period int64
		if v2 {
			raw, err := os.ReadFile(filepath.Join(dir, "cpu.max"))
			fields := strings.Fields(string(raw))
			if err != nil || len(fields) != 2 {
				continue
			}
			if fields[0] == "max" {
				read = true
				continue
			}
			q, _ = strconv.ParseInt(fields[0], 10, 64)
			period, _ = strconv.ParseInt(fields[1], 10, 64)
		} else {
			q = readCgroupInt(dir, "cpu.cfs_quota_us")
			period = readCgroupInt(dir, "cpu.cfs_period_us")
			if q == -1 && period > 0 {
				read = true
				continue
			}
		}
		if q > 0 && period > 0 && q <= math.MaxInt64/1000 {
			read = true
			quota = min(quota, max(1, q*1000/period))
		}
	}
	if read {
		host := int64(runtime.NumCPU()) * 1000
		if quota < math.MaxInt64 {
			if r.CPUFrom == "quota" {
				quota = min(quota, r.MilliCores)
			}
			r.MilliCores, r.CPUFrom = min(host, quota), "quota"
		} else if r.CPUFrom != "quota" {
			r.MilliCores, r.CPUFrom = host, "host"
		}
	}
	return read
}

func (r *hostResources) readMemory(root, group, file string, ceiling int64) {
	for _, dir := range cgroupDirs(root, group) {
		if limit := readCgroupInt(dir, file); limit > 0 && limit < ceiling {
			r.limitMemory(limit / (1 << 20))
		}
	}
}

func (r *hostResources) limitMemory(mib int64) {
	if !r.MemKnown || mib < r.MemMiB {
		r.MemMiB, r.MemKnown = mib, true
	}
}

func readCgroupInt(dir, file string) int64 {
	raw, err := os.ReadFile(filepath.Join(dir, file))
	if err != nil {
		return 0
	}
	v, _ := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	return v
}
