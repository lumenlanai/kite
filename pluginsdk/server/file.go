package server

import (
	"encoding/json"
	"path/filepath"
)

// MetaFile is the _meta key under which the host names the file of a call.
const MetaFile = "com.lumenlan.kite/file"

// InputFileRef is a read-only copy of the file a call is about. The host
// removes it when the call ends.
type InputFileRef struct {
	Path string `json:"path"`
	Name string `json:"name"`
	Size int64  `json:"size"`
}

// InputFile returns the file the host attached to call; false when there is
// none, or when what is there cannot be used.
func InputFile(call Call) (InputFileRef, bool) {
	var ref InputFileRef
	if json.Unmarshal(call.Meta[MetaFile], &ref) != nil || !filepath.IsAbs(ref.Path) || ref.Size < 0 {
		return InputFileRef{}, false
	}
	return ref, true
}
