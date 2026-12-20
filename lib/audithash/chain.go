package audithash

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"sync"
)

// Canonical encodes the sequence, Unix microseconds and ordered application fields.
func Canonical(seq, timeMicro int64, fields []string) string {
	var record strings.Builder
	record.WriteString(strconv.FormatInt(seq, 10))
	record.WriteByte(0x1f)
	record.WriteString(strconv.FormatInt(timeMicro, 10))
	for _, field := range fields {
		record.WriteByte(0x1f)
		record.WriteString(field)
	}
	return record.String()
}

func EntryHash(key []byte, record, predecessor string) string {
	digest := hmac.New(sha256.New, key)
	_, _ = digest.Write([]byte(record + predecessor))
	return hex.EncodeToString(digest.Sum(nil))
}

type Row struct {
	Seq, TimeMicro      int64
	Fields              []string
	PrevHash, EntryHash string
}

type AuditStore interface {
	LoadTail() (int64, string, error)
	AppendRow(Row) error
	LoadAnchor() (int64, string, error)
	ScanFrom(int64, func(Row) error) error
	TailBefore(int64) (int64, string, bool, error)
	UpsertAnchor(int64, string) error
	DeleteOlderThan(int64) (int64, error)
}

type ChainWriter struct {
	lock     sync.Mutex
	backend  AuditStore
	key      []byte
	sequence int64
	tip      string
}

func NewChainWriter(backend AuditStore, key []byte) *ChainWriter {
	return &ChainWriter{backend: backend, key: key}
}

func (chain *ChainWriter) RecoverTail() error {
	chain.lock.Lock()
	defer chain.lock.Unlock()
	sequence, tip, err := chain.backend.LoadTail()
	if err == nil && sequence == 0 {
		sequence, tip, err = chain.backend.LoadAnchor()
	}
	if err == nil {
		chain.sequence, chain.tip = sequence, tip
	}
	return err
}

func (chain *ChainWriter) Append(micros int64, fields []string) (Row, error) {
	chain.lock.Lock()
	defer chain.lock.Unlock()
	record := Row{Seq: chain.sequence + 1, TimeMicro: micros, Fields: fields, PrevHash: chain.tip}
	record.EntryHash = EntryHash(chain.key, Canonical(record.Seq, micros, fields), chain.tip)
	if err := chain.backend.AppendRow(record); err != nil {
		return Row{}, err
	}
	chain.sequence, chain.tip = record.Seq, record.EntryHash
	return record, nil
}

// VerifyLinks 从 tip 起逐行核对 prev 与 entry_hash；全对返回新 tip 与 0，断在哪行返回该行序号。
func VerifyLinks(key []byte, tip string, rows []Row) (next string, brokenSeq int64) {
	for _, record := range rows {
		payload := Canonical(record.Seq, record.TimeMicro, record.Fields)
		if record.PrevHash != tip || record.EntryHash != EntryHash(key, payload, tip) {
			return tip, record.Seq
		}
		tip = record.EntryHash
	}
	return tip, 0
}

func (chain *ChainWriter) VerifyChain() (bool, int64, error) {
	start, tip, err := chain.backend.LoadAnchor()
	if err != nil {
		return false, 0, err
	}
	var broken int64
	mismatch := errors.New("audit link mismatch")
	err = chain.backend.ScanFrom(start, func(record Row) error {
		next, bad := VerifyLinks(chain.key, tip, []Row{record})
		if bad != 0 {
			broken = bad
			return mismatch
		}
		tip = next
		return nil
	})
	if errors.Is(err, mismatch) {
		return false, broken, nil
	}
	return err == nil, 0, err
}

func (chain *ChainWriter) Prune(before int64) (int64, error) {
	seq, tip, exists, err := chain.backend.TailBefore(before)
	if err == nil && exists {
		err = chain.backend.UpsertAnchor(seq, tip)
	}
	if err != nil {
		return 0, err
	}
	return chain.backend.DeleteOlderThan(before)
}
