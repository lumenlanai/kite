package daemon

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Kimi Code 会话状态只读旁路。官方目录：
//
//	$KIMI_CODE_HOME/sessions/<workspaceId>/<sessionId>/state.json
//
// 未覆盖 KIMI_CODE_HOME 时根为 ~/.kimi-code。只读 state.json 的 id/cwd/时间，不碰 config、OAuth 或 key。
const kimiStateMaxBytes = 1 << 20

type kimiSessionState struct {
	ID        string          `json:"id"`
	CWD       string          `json:"cwd"`
	WorkDir   string          `json:"workDir"`
	CreatedAt json.RawMessage `json:"createdAt"`
	UpdatedAt json.RawMessage `json:"updatedAt"`
	Custom    struct {
		CWD string `json:"cwd"`
	} `json:"custom"`
}

type kimiSessionCandidate struct {
	id      string
	dir     string
	updated time.Time
}

func kimiCodeHomeDir() string {
	if root := strings.TrimSpace(os.Getenv("KIMI_CODE_HOME")); root != "" {
		return filepath.Clean(root)
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".kimi-code")
}

func kimiSessionsDir() string {
	root := kimiCodeHomeDir()
	if root == "" {
		return ""
	}
	return filepath.Join(root, "sessions")
}

// kimiLatestSession 严格回扫本次 spawn 后、cwd 与 workspace 相同的最新 Kimi 会话。
// 同机用户可能并行裸跑 kimi；cwd + state.id/目录名 + 创建时间三闸取向「宁漏不串会话」。
func kimiLatestSession(after time.Time, workspace string) (id, dir string) {
	if after.IsZero() || strings.TrimSpace(workspace) == "" {
		return "", ""
	}
	cands := scanKimiSessions(workspace, "", &after)
	if len(cands) == 0 {
		return "", ""
	}
	return cands[0].id, cands[0].dir
}

// kimiSessionByID 定位已持久化 resumeKey 对应的会话目录；仍硬校验 cwd，避免同名/手改记录越界。
func kimiSessionByID(id, workspace string) string {
	if strings.TrimSpace(id) == "" || strings.TrimSpace(workspace) == "" {
		return ""
	}
	cands := scanKimiSessions(workspace, id, nil)
	if len(cands) == 0 {
		return ""
	}
	return cands[0].dir
}

func scanKimiSessions(workspace, wantID string, after *time.Time) []kimiSessionCandidate {
	root := kimiSessionsDir()
	if root == "" {
		return nil
	}
	var out []kimiSessionCandidate
	_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() || entry.Name() != "state.json" || entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return nil
		}
		parts := strings.Split(rel, string(filepath.Separator))
		if len(parts) != 3 || parts[0] == "" || parts[1] == "" { // workspace/session/state.json，拒更深异形路径
			return nil
		}
		sessionID := parts[1]
		if wantID != "" && sessionID != wantID {
			return nil
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > kimiStateMaxBytes {
			return nil
		}
		data, err := readKimiStateFile(path, info)
		if err != nil {
			return nil
		}
		var state kimiSessionState
		if json.Unmarshal(data, &state) != nil || (state.ID != "" && state.ID != sessionID) ||
			!sameWorkspacePath(kimiStateWorkspace(state), workspace) {
			return nil
		}
		created, createdOK := kimiStateTime(state.CreatedAt)
		if after != nil {
			// 新启动回扫必须使用 state 内的真实创建时间；未知/损坏时间不得借 mtime 冒充新会话。
			if !createdOK || created.Before(*after) {
				return nil
			}
		}
		updated, updatedOK := kimiStateTime(state.UpdatedAt)
		if !updatedOK {
			updated = info.ModTime()
		}
		out = append(out, kimiSessionCandidate{id: sessionID, dir: filepath.Dir(path), updated: updated})
		return nil
	})
	sort.Slice(out, func(i, j int) bool {
		if out[i].updated.Equal(out[j].updated) {
			return out[i].id < out[j].id
		}
		return out[i].updated.After(out[j].updated)
	})
	return out
}

// readKimiStateFile 在 WalkDir 检查与实际读取之间再次核对文件身份和大小，避免 state.json 被替换成
// symlink、设备文件或超大文件后跟随读取。KIMI_CODE_HOME 虽属本机用户目录，解析器仍按不可信落盘数据处理。
func readKimiStateFile(path string, walked os.FileInfo) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // path 来自 KIMI_CODE_HOME 固定树枚举，不接远端输入
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(walked, opened) || opened.Size() <= 0 || opened.Size() > kimiStateMaxBytes {
		return nil, os.ErrInvalid
	}
	return io.ReadAll(io.LimitReader(f, kimiStateMaxBytes+1))
}

func kimiStateWorkspace(state kimiSessionState) string {
	for _, value := range []string{state.CWD, state.WorkDir, state.Custom.CWD} {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// Kimi Code 0.27.0 的已发布 v1 metadata 用 RFC3339 字符串 + workDir 且省略 id；当前 v2 engine
// 用 epoch-ms + cwd + id。两种都由官方 reader 兼容，Kite 同样双读；未知值显式失败，由调用方决定
// 是否允许 mtime 降级（排序可降级，新会话 spawn 边界不可降级）。
func kimiStateTime(raw json.RawMessage) (time.Time, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return time.Time{}, false
	}
	var millis float64
	if json.Unmarshal(raw, &millis) == nil && millis > 0 {
		return time.UnixMilli(int64(millis)), true
	}
	var value string
	if json.Unmarshal(raw, &value) == nil {
		if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil {
			return parsed, true
		}
	}
	return time.Time{}, false
}
