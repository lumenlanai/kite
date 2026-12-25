package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"

	"go.uber.org/zap"
)

// releaseJobsRoot 解析任务目录根：显式配置优先，否则放在 conf 目录旁（与 daemon 事件 outbox 同处，
// 持久、非 tmpfs）。解析不出来返回空串，本机即视为不支持发布任务。
func releaseJobsRoot(cfg *Config) string {
	if cfg != nil && cfg.ReleaseJobsDir != "" {
		if filepath.IsAbs(cfg.ReleaseJobsDir) {
			return filepath.Clean(cfg.ReleaseJobsDir)
		}
		return ""
	}
	confPath := strings.TrimSpace(os.Getenv("KITE_DAEMON_CONF_FILE"))
	if confPath == "" {
		confPath = defaultConfFile()
	}
	if confPath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(confPath), releaseJobsDirName)
}

// resolveReleaseCheckoutRoot 解析专用发布 checkout 根：显式配置优先（必须绝对路径，否则视为未配置），
// 缺省取当前用户主目录下的 release 目录。取不到主目录返回空串——此时本机不作为发布机。
func resolveReleaseCheckoutRoot(configured string) string {
	configured = strings.TrimSpace(configured)
	if configured != "" {
		if filepath.IsAbs(configured) {
			return filepath.Clean(configured)
		}
		return ""
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, "release")
	}
	return ""
}

// parseReleaseIgnoredAllow 解析 KITE_DAEMON_RELEASE_IGNORED_ALLOW：发布 checkout 里允许存在的被忽略路径
// （逗号分隔的相对路径，如 node_modules）。绝对路径或含 .. 一律报错。
func parseReleaseIgnoredAllow(raw string) ([]string, error) {
	var out []string
	for _, item := range splitCSV(raw) {
		clean := filepath.ToSlash(filepath.Clean(strings.TrimSpace(item)))
		if clean == "." || filepath.IsAbs(item) || clean == ".." || strings.HasPrefix(clean, "../") {
			return nil, fmt.Errorf("KITE_DAEMON_RELEASE_IGNORED_ALLOW: %q 必须是发布目录内的相对路径", item)
		}
		out = append(out, clean)
	}
	return out, nil
}

// initReleaseJobs 在 RelayLink 构造时建任务管理器：本机跑不了发布任务就保持 nil。没登记任何入口时也建，
// 登记文件在重连时读到即可生效；是否声明能力仍看有没有入口。
func (l *RelayLink) initReleaseJobs() {
	if l.cfg == nil {
		return
	}
	// 只有登记过入口的电脑才提示为什么不能发布。
	_, statErr := os.Lstat(releaseEntriesPath())
	registered := len(l.cfg.ReleaseEntries) > 0 || statErr == nil
	log := zap.NewNop()
	if registered {
		log = l.log
	}
	root := releaseJobsRoot(l.cfg)
	if root == "" {
		log.Warn("发布任务：无法确定任务目录（未找到 conf 路径），本机不作为发布机")
		return
	}
	if l.cfg.ReleaseCheckoutRoot == "" {
		log.Warn("发布任务：无法确定专用发布目录，本机不作为发布机")
		return
	}
	launcher, err := newSystemdJobLauncher()
	if err != nil {
		log.Warn("发布任务：本机不能作为发布机", zap.Error(err))
		return
	}
	l.jobs = newReleaseJobManager(root, nil, l.cfg.ReleaseCheckoutRoot, l.cfg.ReleaseJobEnv, launcher, l.log)
	l.jobs.ignoredAllow = l.cfg.ReleaseIgnoredAllow
	l.jobs.SetEmitter(l.emitJobStatus)
	l.reloadReleaseEntries()
	// 有有效入口才建任务目录；之后才登记的，起任务时再建。
	if l.jobs.Supported() {
		if err := os.MkdirAll(root, 0o700); err != nil {
			log.Warn("发布任务：创建任务目录失败，本机不作为发布机", zap.String("dir", root), zap.Error(err))
			l.jobs = nil
		}
	}
}

// startReleaseJobs 在 Run 起点调：接回重启前仍在跑的任务。
func (l *RelayLink) startReleaseJobs() {
	if l.jobs != nil {
		l.jobs.Resume()
	}
}

func (l *RelayLink) emitJobStatus(st wire.JobStatus) {
	if f, err := wire.NewFrame(wire.TypeJobStatus, st); err == nil {
		l.emit(f)
	}
}

// handleReleaseJobFrame 处理 relay 下发的 job.start / job.status / job.cancel。
// 起任务含文件摘要计算与 systemd-run，走 goroutine 不堵读循环；回执一律是一条 job.status。
func (l *RelayLink) handleReleaseJobFrame(f wire.Frame) {
	switch f.Type {
	case wire.TypeJobStart:
		var req wire.JobStart
		if f.Decode(&req) != nil {
			l.rejectBadJobFrame(f)
			return
		}
		go func() {
			var st wire.JobStatus
			if l.jobs == nil {
				st = wire.JobStatus{
					ReqID: req.ReqID, JobID: req.JobID, State: wire.JobStateRejected,
					RejectCode: wire.JobRejectUnsupported, Message: "这台电脑不能执行发布任务",
				}
				if runtime.GOOS != "linux" {
					st.Message = agenttext.T(agenttext.ZH, "daemon.release.linux_only", nil)
				}
			} else {
				st = l.jobs.Start(req)
			}
			l.emitJobStatus(st)
		}()
	case wire.TypeJobStatus:
		var q wire.JobStatus
		if f.Decode(&q) != nil {
			l.rejectBadJobFrame(f)
			return
		}
		go func() {
			st := wire.JobStatus{ReqID: q.ReqID, JobID: q.JobID, State: wire.JobStateUnknown}
			if l.jobs != nil {
				st = l.jobs.Status(q)
			}
			l.emitJobStatus(st)
		}()
	case wire.TypeJobCancel:
		var req wire.JobCancel
		if f.Decode(&req) != nil {
			l.rejectBadJobFrame(f)
			return
		}
		go func() {
			st := wire.JobStatus{ReqID: req.ReqID, JobID: req.JobID, State: wire.JobStateUnknown}
			if l.jobs != nil {
				st = l.jobs.Cancel(req)
			}
			l.emitJobStatus(st)
		}()
	}
}

// rejectBadJobFrame 对解不开的 job.* 帧也要回一条 bad_request：relay 在等回执，静默丢弃会让它只能超时。
// 尽力从帧里捞出 reqId / jobId 回显（payload 类型错位时也许仍能读到这两个字段）。
func (l *RelayLink) rejectBadJobFrame(f wire.Frame) {
	var ids struct {
		ReqID string `json:"reqId"`
		JobID string `json:"jobId"`
	}
	_ = f.Decode(&ids)
	l.emitJobStatus(wire.JobStatus{
		ReqID: ids.ReqID, JobID: ids.JobID, State: wire.JobStateRejected,
		RejectCode: wire.JobRejectBadRequest, Message: "请求格式不合法",
	})
}

// runningReleaseJobs 返回本机在跑的发布任务号；有任务在跑时本机视为忙碌，排空式自更新一律跳过
// （含用户「立即升级」与避让上限到期的强制路径——发布脚本被中途打断比晚升级几小时代价大得多）。
func (l *RelayLink) runningReleaseJobs() []string { return l.jobs.Running() }
