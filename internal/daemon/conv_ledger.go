package daemon

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/convproj"
)

// 配对账本：对话页里「这条是云鸢送的（网页上说的话、别的会话发来的、云鸢自己的提醒）」只在配对那一刻知道——
// 原生记录文件里只有一段用户输入的文字。账本把每次配对的结果按记录条目编号追加写在 conf 目录下，
// daemon 重启 / 升级或整体重建重放之后按编号套回，历史上的提醒不会变回用户气泡。
// 读不到、写不进都不影响对话投影，只是退回到只在这次运行里认——但不能悄悄退：每个会话第一次读 / 写失败都打一条 warn，
// 否则「重启后提醒变回用户气泡」找不到原因。

const (
	convLedgerSubdir   = "conv-pairs"
	convLedgerMaxBytes = 16 << 20            // 单个会话的账本上限；再大就不再追加
	convLedgerMaxAge   = 30 * 24 * time.Hour // 超过这么久没动过的账本在 daemon 启动后第一次建账本时清掉
)

var convLedgerPruneOnce sync.Once

// convLedgerRemove 是清理过期账本用的删除函数；单独成变量只为让测试能造出「删不掉」。
var convLedgerRemove = os.Remove

// convLedgerDir 与 credFilePath 同一个位置规则：conf 文件同目录优先，其次用户配置目录；两者都取不到就没有账本。
func convLedgerDir() string {
	if cf := strings.TrimSpace(os.Getenv("KITE_DAEMON_CONF_FILE")); cf != "" {
		return filepath.Join(filepath.Dir(cf), convLedgerSubdir)
	}
	if dir, err := os.UserConfigDir(); err == nil && dir != "" {
		return filepath.Join(dir, "kite", convLedgerSubdir)
	}
	return ""
}

func convLedgerSafeName(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

type convFileLedger struct {
	dir, path string
	log       *zap.Logger
	mu        sync.Mutex
	seen      map[string]bool
	size      int64
	// 每个会话每个方向只在第一次失败时打 warn，免得一块坏盘把日志刷满。
	loadWarned, saveWarned bool
}

func (l *convFileLedger) warnLoad(msg string, err error) {
	if l.loadWarned {
		return
	}
	l.loadWarned = true
	l.log.Warn(msg, zap.String("path", l.path), zap.Error(err))
}

func (l *convFileLedger) warnSave(msg string, err error) {
	if l.saveWarned {
		return
	}
	l.saveWarned = true
	l.log.Warn(msg, zap.String("path", l.path), zap.Error(err))
}

// newConvFileLedger 为一个会话建账本；没有可用目录或会话编号不适合当文件名时返回 nil（不落盘）。
func newConvFileLedger(sessionID string, log *zap.Logger) convproj.Ledger {
	if log == nil {
		log = zap.NewNop()
	}
	dir := convLedgerDir()
	if dir == "" || !convLedgerSafeName(sessionID) {
		return nil
	}
	convLedgerPruneOnce.Do(func() { pruneConvLedgers(dir, time.Now(), log) })
	return &convFileLedger{dir: dir, path: filepath.Join(dir, sessionID+".jsonl"), log: log, seen: map[string]bool{}}
}

func (l *convFileLedger) Load() []convproj.PairRecord {
	l.mu.Lock()
	defer l.mu.Unlock()
	f, err := os.Open(l.path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) { // 还没有账本是常态；打不开是别的原因（权限、坏盘）
			l.warnLoad("配对账本读不开，重启后云鸢送的话可能变回用户气泡", err)
		}
		return nil
	}
	defer f.Close()
	var out []convproj.PairRecord
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		var r convproj.PairRecord
		if json.Unmarshal(sc.Bytes(), &r) != nil || r.ItemID == "" {
			continue // 写到一半被打断的行、别的版本写的行：跳过，不影响其余
		}
		l.seen[r.ItemID] = true
		out = append(out, r)
	}
	if err := sc.Err(); err != nil {
		l.warnLoad("配对账本读到一半出错，后面的记录没读进来", err)
	}
	if st, err := f.Stat(); err == nil {
		l.size = st.Size()
	}
	return out
}

func (l *convFileLedger) Save(r convproj.PairRecord) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if r.ItemID == "" || l.seen[r.ItemID] || l.size >= convLedgerMaxBytes {
		return
	}
	b, err := json.Marshal(r)
	if err != nil {
		l.warnSave("配对账本编码失败，这一条没落盘", err)
		return
	}
	if err := os.MkdirAll(l.dir, 0o700); err != nil {
		l.warnSave("配对账本目录建不出来，配对结果只在这次运行里有效", err)
		return
	}
	f, err := os.OpenFile(l.path, os.O_APPEND|os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		l.warnSave("配对账本打不开，配对结果只在这次运行里有效", err)
		return
	}
	defer f.Close()
	line := append(b, '\n')
	// 上次写到一半被打断（磁盘满、进程被杀）时，文件末尾没有换行：先补一个，免得这一条接在残行后面读不出来。
	if st, err := f.Stat(); err == nil && st.Size() > 0 {
		last := make([]byte, 1)
		if _, err := f.ReadAt(last, st.Size()-1); err == nil && last[0] != '\n' {
			line = append([]byte{'\n'}, line...)
		}
	}
	n, err := f.Write(line)
	l.size += int64(n)
	if err != nil || n != len(line) {
		if err == nil {
			err = errors.New("short write")
		}
		l.warnSave("配对账本写入失败，这一条没落盘", err)
		return
	}
	l.seen[r.ItemID] = true
}

func pruneConvLedgers(dir string, now time.Time, log *zap.Logger) {
	if log == nil {
		log = zap.NewNop()
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Warn("配对账本目录读不开，过期账本没清", zap.String("dir", dir), zap.Error(err))
		}
		return
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		if info, err := e.Info(); err == nil && now.Sub(info.ModTime()) > convLedgerMaxAge {
			if err := convLedgerRemove(filepath.Join(dir, e.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
				log.Warn("过期的配对账本删不掉", zap.String("path", filepath.Join(dir, e.Name())), zap.Error(err))
			}
		}
	}
}
