package daemon

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"sync"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

// 子任务自己的过程（conv.subtask.request → conv.subtask.process）。
//
// 过程不随父条目下发：每次请求从那台电脑上的原生记录现读（Claude：<主记录>/subagents/agent-<id>.jsonl；
// Codex：子线程 rollout），用与主对话同一个投影器（convproj，Options.Child）投成 ConvItem，按窗口返回。
// 每个对话最多缓存 subtaskProcCacheMax 个子任务的投影，请求只读追加的字节。

const (
	subtaskProcCacheMax = 4
	// 首次读的文件超过这个大小，从倒数这么多字节之后的下一个换行起读，并回 headOmitted。
	subtaskFirstReadMax = 16 << 20
	// 一次请求最多追读多少块（防一次请求占住太久）。
	subtaskReadChunksMax = 64
	subtaskWindowMax     = 200
)

// subtaskFile 是 Codex 子线程 rollout 的登记：接入程序发现并核对过的文件，与它沿用历史的起点。
type subtaskFile struct {
	path         string
	startOrdinal int64
}

// childProcess 是一个子任务的投影与它的读游标。
type childProcess struct {
	mu          sync.Mutex
	vendor      string
	path        string
	startOrd    int64
	tail        nativeTail
	proj        *convproj.Projection
	started     bool
	headOmitted bool
	used        uint64
	sess        *ptySession
}

// subtaskState 挂在 ptySession 上，subtaskMu 守 procs / files / seq。
type subtaskState struct {
	mu    sync.Mutex
	procs map[string]*childProcess
	files map[string]subtaskFile
	seq   uint64

	// metaMu 单独守 metas（子任务元数据路径 → 派出动作 id），扫目录时持有，不挡过程请求的其它部分。
	metaMu sync.Mutex
	metas  map[string]string
}

// noteSubtaskFile 登记一份 Codex 子线程 rollout（key = agent path）。tail goroutine 在核对完父子关系后调用。
func (s *ptySession) noteSubtaskFile(agentPath, path string, startOrdinal int64) {
	if agentPath == "" || path == "" {
		return
	}
	s.subtask.mu.Lock()
	defer s.subtask.mu.Unlock()
	if s.subtask.files == nil {
		s.subtask.files = map[string]subtaskFile{}
	}
	s.subtask.files[agentPath] = subtaskFile{path: path, startOrdinal: startOrdinal}
}

// dropSubtaskProcs 对话结束时清掉全部子任务投影。
func (s *ptySession) dropSubtaskProcs() {
	s.subtask.mu.Lock()
	s.subtask.procs = nil
	s.subtask.mu.Unlock()
}

// SubtaskConv 回应 relay 转来的子任务过程请求。没有可读的对话一律回 ended。
func (p *ProcSupervisor) SubtaskConv(cmd wire.ConvSubtaskRequest) {
	p.mu.Lock()
	sess := p.sessions[cmd.SessionID]
	p.mu.Unlock()
	s, ok := sess.(*ptySession)
	if !ok || s.waitDone.Load() {
		reply := wire.ConvSubtaskProcess{SessionID: cmd.SessionID, RequestID: cmd.RequestID, ActionID: cmd.ActionID, Reason: wire.ConvSubtaskProcessEnded}
		if f, err := wire.NewFrame(wire.TypeConvSubtaskProcess, reply); err == nil {
			p.emitConv(f)
		}
		return
	}
	s.emitConvFrame(wire.TypeConvSubtaskProcess, s.subtaskProcess(cmd))
}

func (s *ptySession) subtaskProcess(cmd wire.ConvSubtaskRequest) wire.ConvSubtaskProcess {
	reply := wire.ConvSubtaskProcess{SessionID: cmd.SessionID, RequestID: cmd.RequestID, ActionID: cmd.ActionID}
	if s.convProj == nil {
		reply.Reason = wire.ConvSubtaskProcessUnavailable
		return reply
	}
	if cmd.ActionID == "" || !s.convProj.SubtaskActionExists(cmd.ActionID) {
		reply.Reason = wire.ConvSubtaskProcessNotFound
		return reply
	}
	vendor, key, ok := s.convProj.SubtaskSource(cmd.ActionID)
	if !ok {
		// 前台子任务刚派出、定时读取还没轮到：当场补登记一次。
		main, _ := s.convSrcPath.Load().(string)
		s.registerClaudeSubtasks(main)
		vendor, key, ok = s.convProj.SubtaskSource(cmd.ActionID)
	}
	if !ok {
		reply.Reason = wire.ConvSubtaskProcessNotFound
		return reply
	}
	path, startOrd, ok := s.subtaskNativePath(vendor, key)
	if !ok {
		reply.Reason = wire.ConvSubtaskProcessNotFound
		return reply
	}
	child := s.subtaskChild(vendor, path, startOrd)
	child.mu.Lock()
	defer child.mu.Unlock()
	if !child.sync() {
		reply.Reason = wire.ConvSubtaskProcessNotFound
		return reply
	}
	limit := cmd.Limit
	if limit <= 0 || limit > subtaskWindowMax {
		limit = subtaskWindowMax
	}
	snap := child.proj.Snapshot(wire.ConvSnapshotRequest{SessionID: cmd.SessionID, BeforeSeq: cmd.BeforeSeq, SinceRev: cmd.SinceRev, Epoch: cmd.Epoch, Limit: limit})
	if !snap.Support.Supported {
		reply.Reason = wire.ConvSubtaskProcessUnavailable
		return reply
	}
	reply.OK = true
	reply.Epoch, reply.Rev, reply.LastSeq, reply.OlderSeq = snap.Epoch, snap.Rev, snap.LastSeq, snap.OlderSeq
	reply.Items, reply.Delta, reply.Retracted = snap.Items, snap.Delta, snap.Retracted
	reply.HeadOmitted = child.headOmitted
	return reply
}

// subtaskNativePath 找子任务原生记录的路径。Claude 只认合法 agentId；Codex 只认接入程序登记过的子线程文件。
func (s *ptySession) subtaskNativePath(vendor, key string) (path string, startOrdinal int64, ok bool) {
	if locate := subtaskPathFor(vendor); locate != nil {
		return locate(s, key)
	}
	return "", 0, false
}

func trimJSONL(path string) string {
	if filepath.Ext(path) == ".jsonl" {
		return path[:len(path)-len(".jsonl")]
	}
	return path
}

// subtaskChild 取（或新建）这份记录的投影；超过 subtaskProcCacheMax 个时淘汰最久没用的。
func (s *ptySession) subtaskChild(vendor, path string, startOrd int64) *childProcess {
	s.subtask.mu.Lock()
	defer s.subtask.mu.Unlock()
	if s.subtask.procs == nil {
		s.subtask.procs = map[string]*childProcess{}
	}
	s.subtask.seq++
	if c := s.subtask.procs[path]; c != nil {
		c.used = s.subtask.seq
		return c
	}
	if len(s.subtask.procs) >= subtaskProcCacheMax {
		var oldest string
		for k, c := range s.subtask.procs {
			if oldest == "" || c.used < s.subtask.procs[oldest].used {
				oldest = k
			}
		}
		delete(s.subtask.procs, oldest)
	}
	c := &childProcess{vendor: vendor, path: path, startOrd: startOrd, sess: s, used: s.subtask.seq}
	c.reset()
	s.subtask.procs[path] = c
	return c
}

func (c *childProcess) reset() {
	c.tail = nativeTail{path: c.path}
	c.started, c.headOmitted = false, false
	c.proj = convproj.New(convproj.Options{
		SessionID: c.sess.sessionID,
		Version:   "",
		Cwd:       c.sess.workspace,
		Vendor:    c.vendor,
		Mask:      convMaskBeforeClip,
		Child:     true,
	})
}

func (c *childProcess) limits() nativeLimits {
	if conv := agentRows[c.vendor].conv; conv != nil && conv.subtaskTail.limits != (nativeLimits{}) {
		return conv.subtaskTail.limits
	}
	return claudeTailLimits
}

// sync 把记录里新追加的内容读进投影。记录不存在回 false。
func (c *childProcess) sync() bool {
	lim := c.limits()
	size, ok := c.tail.size(lim.timeout)
	if !ok {
		return false
	}
	if !c.started {
		c.started = true
		if size > subtaskFirstReadMax {
			c.tail.offset, c.tail.align, c.headOmitted = size-subtaskFirstReadMax, true, true
		}
	}
	for i := 0; i < subtaskReadChunksMax; i++ {
		chunk, ok, rewound := c.tail.readChunk(lim)
		if rewound {
			c.reset()
			c.started = true
			continue
		}
		if !ok || len(chunk) == 0 {
			break
		}
		var lines []convproj.Line
		c.tail.splitLines(chunk, nativeSink{line: func(l nativeLine) {
			line := l.Data
			if c.startOrd > 0 && subtaskOrdinal(c.vendor) {
				var r struct {
					Ordinal *int64 `json:"ordinal"`
				}
				if json.Unmarshal(line, &r) == nil && r.Ordinal != nil && *r.Ordinal < c.startOrd {
					return // 子线程沿用的父线程历史，不是它自己做的
				}
			}
			lines = append(lines, convproj.Line{Data: bytes.Clone(line), Off: l.Start, End: l.End, Slim: l.Slim})
		}, drop: func(d nativeDrop) {
			logNativeDrop(c.sess.nativeLog(), c.sess.sessionID, c.path, d)
			c.proj.NoteDropped(d.Drop)
		}})
		c.proj.FeedBatchNoDefer(lines, timeNow().UnixMilli())
	}
	return true
}
