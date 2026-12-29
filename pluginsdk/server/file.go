package server

import (
	"encoding/json"
	"path/filepath"
	"strings"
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
// none, or when what is there cannot be used. The path has to be absolute and
// already clean, which leaves no ".." in it, and the size has to be stated.
func InputFile(call Call) (InputFileRef, bool) {
	var in struct {
		Path string `json:"path"`
		Name string `json:"name"`
		Size *int64 `json:"size"`
	}
	if json.Unmarshal(call.Meta[MetaFile], &in) != nil || !filepath.IsAbs(in.Path) ||
		filepath.Clean(in.Path) != in.Path || strings.ContainsRune(in.Path, 0) ||
		in.Size == nil || *in.Size < 0 {
		return InputFileRef{}, false
	}
	return InputFileRef{Path: in.Path, Name: in.Name, Size: *in.Size}, true
}
