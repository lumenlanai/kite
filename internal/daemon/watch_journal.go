package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// watch_journal.go —— <conf目录>/watches.json：观察的本机日志。
//
// 只承担两件事：① 没被 relay 确认的结局先留在这里，重连后按原编号补报；
// ② macOS 上记下 {pid, 启动时刻}，daemon 重新启动时按它收割残留进程（Linux 靠 pdeathsig，Windows 靠 Job Object）。
// 每次变更带一个递增序号，由单个写入协程串行写盘，序号落后的旧快照直接跳过。

type watchProcRecord struct {
	WatchID   string `json:"watchId"`
	PID       int    `json:"pid"`
	ProcStart string `json:"procStart,omitempty"`
}

type watchJournalDoc struct {
	Results []wire.WatchStateFrame `json:"results"`
	Procs   []watchProcRecord      `json:"procs"`
}

type watchJournal struct {
	path string
	log  *zap.Logger

	mu   sync.Mutex // 护 doc 与 ver
	doc  watchJournalDoc
	ver  uint64
	kick chan struct{}
	once sync.Once

	wmu     sync.Mutex // 串行写盘；护 written
	written uint64

	// recordHook 是单测接缝：非 nil 时 recordProc 先调它，返回错误就当登记失败。
	recordHook func(watchID string, pid int) error
}

func watchJournalPath() string {
	conf := daemonConfPath()
	if conf == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(conf), "watches.json")
}

func openWatchJournal(log *zap.Logger) *watchJournal {
	if log == nil {
		log = zap.NewNop()
	}
	j := &watchJournal{path: watchJournalPath(), log: log, kick: make(chan struct{}, 1)}
	if j.path != "" {
		if data, err := os.ReadFile(j.path); err == nil {
			_ = json.Unmarshal(data, &j.doc)
		}
	}
	return j
}

func (j *watchJournal) mutate(fn func(d *watchJournalDoc)) {
	j.mu.Lock()
	fn(&j.doc)
	j.ver++
	j.mu.Unlock()
	j.once.Do(func() {
		go func() {
			for range j.kick {
				j.flush()
			}
		}()
	})
	select {
	case j.kick <- struct{}{}:
	default:
	}
}

// flush 把当前内容写盘；序号没有前进就跳过。写入协程与单测共用。
func (j *watchJournal) flush() {
	if err := j.write(); err != nil {
		j.log.Warn("观察日志写盘失败", zap.Error(err))
	}
}

// write 是 flush 的本体，把写盘错误交给调用方（登记进程要据此拒绝放行）。
func (j *watchJournal) write() error {
	if j.path == "" {
		return nil
	}
	j.wmu.Lock()
	defer j.wmu.Unlock()
	j.mu.Lock()
	ver := j.ver
	if ver <= j.written {
		j.mu.Unlock()
		return nil
	}
	data, err := json.Marshal(j.doc)
	j.mu.Unlock()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(j.path), 0o700); err != nil {
		return err
	}
	tmp := j.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, j.path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	j.written = ver
	return nil
}

// addResult 记下一条没被确认的结局；超过 50 条丢最旧的一条并写本机审计。
func (j *watchJournal) addResult(f wire.WatchStateFrame) {
	j.mutate(func(d *watchJournalDoc) {
		for i := range d.Results {
			if d.Results[i].WatchID == f.WatchID {
				d.Results[i] = f
				return
			}
		}
		d.Results = append(d.Results, f)
		if len(d.Results) > wire.WatchPendingResultMax {
			j.log.Warn("观察结局日志超过上限，丢弃最旧一条", zap.String("watchId", d.Results[0].WatchID))
			d.Results = d.Results[1:]
		}
	})
}

func (j *watchJournal) ack(watchID string, seq int64) {
	j.mutate(func(d *watchJournalDoc) {
		for i := range d.Results {
			if d.Results[i].WatchID == watchID && d.Results[i].Seq <= seq {
				d.Results = append(d.Results[:i], d.Results[i+1:]...)
				return
			}
		}
	})
}

func (j *watchJournal) results() []wire.WatchStateFrame {
	j.mu.Lock()
	defer j.mu.Unlock()
	return append([]wire.WatchStateFrame(nil), j.doc.Results...)
}

func (j *watchJournal) result(watchID string) (wire.WatchStateFrame, bool) {
	for _, f := range j.results() {
		if f.WatchID == watchID {
			return f, true
		}
	}
	return wire.WatchStateFrame{}, false
}

// recordProc 只在 macOS 上写：Linux 的 pdeathsig 与 Windows 的 Job Object 不需要这份记录。
// 登记没落盘就返回错误：调用方不放行，用户命令不会执行。
func (j *watchJournal) recordProc(watchID string, pid int) error {
	if j.recordHook != nil {
		if err := j.recordHook(watchID, pid); err != nil {
			return err
		}
	}
	if !watchRecordsProcs {
		return nil
	}
	rec := watchProcRecord{WatchID: watchID, PID: pid, ProcStart: watchProcStart(pid)}
	j.mutate(func(d *watchJournalDoc) {
		for i := range d.Procs {
			if d.Procs[i].WatchID == watchID {
				d.Procs[i] = rec
				return
			}
		}
		d.Procs = append(d.Procs, rec)
	})
	return j.write() // 先登记、后放行：放行之前这条记录必须已经落盘
}

func (j *watchJournal) clearProc(watchID string) {
	if !watchRecordsProcs {
		return
	}
	j.mutate(func(d *watchJournalDoc) {
		for i := range d.Procs {
			if d.Procs[i].WatchID == watchID {
				d.Procs = append(d.Procs[:i], d.Procs[i+1:]...)
				return
			}
		}
	})
}

// takeProcs 取出上次 daemon 留下的进程记录（并清空），供启动时收割。
func (j *watchJournal) takeProcs() []watchProcRecord {
	j.mu.Lock()
	procs := j.doc.Procs
	j.mu.Unlock()
	if len(procs) == 0 {
		return nil
	}
	j.mutate(func(d *watchJournalDoc) { d.Procs = nil })
	return procs
}
