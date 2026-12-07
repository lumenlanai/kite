package ext

import "time"

// ActionDoc 是档案里一个文件的一个版本。Content 只在读单个版本时带，列表里为空。
type ActionDoc struct {
	State       string     `json:"state,omitempty"`
	Rev         uint64     `json:"rev"`
	Warnings    []string   `json:"warnings,omitempty"`
	TaskID      string     `json:"taskId"`
	Owner       string     `json:"-"`
	Path        string     `json:"path"`
	Version     int        `json:"version"`
	Kind        string     `json:"kind"`
	SHA256      string     `json:"sha256"`
	Size        int        `json:"size"`
	Content     []byte     `json:"-"`
	WriterKind  string     `json:"writerKind,omitempty"`
	WriterID    string     `json:"writerId,omitempty"`
	FinalizedAt *time.Time `json:"finalizedAt,omitempty"`
	CreatedAt   time.Time  `json:"createdAt"`
}

// DocSlice 是分段读文件的一段。offset / limit 按字符（rune）算，与归档读取同一口径。
type DocSlice struct {
	ActionDoc
	Text         string `json:"text"`
	Offset       int    `json:"offset"`
	Returned     int    `json:"returned"`
	TotalRunes   int    `json:"totalRunes"`
	Truncated    bool   `json:"truncated"`
	NextOffset   int    `json:"nextOffset,omitempty"`
	Binary       bool   `json:"binary,omitempty"`
	Link         string `json:"link,omitempty"`
	DownloadPath string `json:"downloadPath,omitempty"`
	Encoding     string `json:"encoding,omitempty"`
	Data         string `json:"data,omitempty"`
}
