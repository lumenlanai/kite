package archivestore

import (
	"encoding/hex"
	"strings"
)

func ValidSessionFileScope(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for _, r := range s {
		if !(r == '-' || r == '_' || r == '.' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')) {
			return false
		}
	}
	return strings.Trim(s, ".") == s // 禁 "."/".." 系路径段
}

func ValidFileTransferKey(key, ref string) bool {
	raw, err := hex.DecodeString(ref)
	if err != nil || len(raw) != 16 {
		return false
	}
	parts := strings.Split(key, "/")
	return len(parts) == 5 && parts[0] == "kite" && parts[1] == "u" && parts[2] != "" && parts[2] != "." && parts[2] != ".." && parts[3] == "filexfer" && parts[4] == ref
}
