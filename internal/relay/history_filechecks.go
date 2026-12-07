package relay

import (
	"context"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/internal/convproj"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// read_conversation 的文件部分：正文占位转成智能体能读的 [[embed:N]]，并在读取这一刻问一次
// 条目里出现的文件还在不在（与网页同一守门 fileGuardPolicy、同一条 file.stat）。

// historyFileStatWait 是 read_conversation 等 file.stat 回包的上限（与读进行中对话同一口径）。
var historyFileStatWait = sessionToolConvWait

// embedRefsForAgent 把每条 text 条目正文里的占位换成 [[embed:N]]（N 即 embeds 下标）。不改原切片。
func embedRefsForAgent(items []wire.ConvItem) []wire.ConvItem {
	var out []wire.ConvItem
	for i, it := range items {
		if it.Kind != wire.ConvKindText || len(it.Embeds) == 0 {
			continue
		}
		if out == nil {
			out = append([]wire.ConvItem(nil), items...)
		}
		out[i].Text = convproj.ReplaceEmbeds(it.Text, func(n int) string {
			if n < 0 || n >= len(it.Embeds) {
				return ""
			}
			return "[[embed:" + strconv.Itoa(n) + "]]"
		})
	}
	if out == nil {
		return items
	}
	return out
}

// conversationFilePaths 收集这一窗里 kind=file 的 embeds 与附件路径（去重，按出现顺序）。
func conversationFilePaths(items []wire.ConvItem) []string {
	seen := map[string]bool{}
	var paths []string
	add := func(p string) {
		if p != "" && !seen[p] {
			seen[p] = true
			paths = append(paths, p)
		}
	}
	for _, it := range items {
		switch it.Kind {
		case wire.ConvKindText:
			for _, e := range it.Embeds {
				if e.Kind == wire.ConvEmbedKindFile {
					add(e.Path)
				}
			}
		case wire.ConvKindUser:
			for _, att := range it.Attachments {
				add(att.Path)
			}
		}
	}
	return paths
}

// presenceOf 把 file.stat 的一条结果翻成 ConvFileCheck.Presence。
func presenceOf(e wire.FileStatEntry) string {
	switch {
	case e.Exists && e.Kind == wire.FileStatKindFile:
		return wire.ConvFilePresent
	case e.Exists:
		return wire.ConvFileOutside
	case e.Reason == wire.FileStatReasonMissing:
		return wire.ConvFileMissing
	case e.Reason == wire.FileStatReasonOutside, e.Reason == wire.FileStatReasonDenied, e.Reason == wire.FileStatReasonNotFile:
		return wire.ConvFileOutside
	}
	return wire.ConvFileUnknown
}

// conversationFileChecks 问会话所在电脑：这些路径此刻还在不在。电脑不在线 → machine_offline；问不到 → unknown。
func (a *App) conversationFileChecks(ctx context.Context, owner, machineID, root string, items []wire.ConvItem) []wire.ConvFileCheck {
	paths := conversationFilePaths(items)
	if len(paths) == 0 {
		return nil
	}
	checks := make([]wire.ConvFileCheck, len(paths))
	for i, p := range paths {
		checks[i] = wire.ConvFileCheck{Path: p, Presence: wire.ConvFileUnknown}
	}
	if machineID == "" || root == "" {
		return checks
	}
	if !a.hub.DaemonOnline(machineID) {
		for i := range checks {
			checks[i].Presence = wire.ConvFileMachineOffline
		}
		return checks
	}
	ask := paths
	if len(ask) > wire.MaxFileStatPaths {
		ask = ask[:wire.MaxFileStatPaths] // 超出的留 unknown
	}
	policy, allowed := a.fileGuardPolicy(owner, machineID, root, "file.read")
	if !allowed {
		return checks
	}
	reqID := uuid.NewString()
	responses := make(chan wire.Frame, 1)
	if !a.fileReqs.recordAgent(reqID, owner, machineID, root, func(f wire.Frame) {
		select {
		case responses <- f:
		default:
		}
	}) {
		return checks
	}
	defer a.fileReqs.consume(reqID)
	frame, err := wire.NewFrame(wire.TypeFileStatRequest, wire.FileStatRequest{ReqID: reqID, MachineID: machineID, Root: root, Paths: ask, WorkspacePolicy: policy})
	if err != nil || !a.routeToDaemon(machineID, frame) {
		return checks
	}
	timer := time.NewTimer(historyFileStatWait)
	defer timer.Stop()
	select {
	case f := <-responses:
		var resp wire.FileStatResponse
		if f.Decode(&resp) != nil || resp.Status != wire.FileStatusOK {
			return checks
		}
		for i, e := range resp.Entries {
			if i < len(ask) && e.Path == ask[i] {
				checks[i].Presence = presenceOf(e)
				if checks[i].Presence == wire.ConvFilePresent {
					checks[i].ReadWith = sessiontools.ReadConversationFile
				}
			}
		}
	case <-timer.C:
	case <-ctx.Done():
	}
	return checks
}
