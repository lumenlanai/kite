//go:build linux

package daemon

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func processWritableFiles(pgid int) ([]nativeWritableFile, error) {
	members, err := listProcGroup(pgid)
	if err != nil {
		return nil, err
	}
	var paths []nativeWritableFile
	for _, m := range members {
		dir := filepath.Join("/proc", strconv.Itoa(m.PID))
		fds, err := os.ReadDir(filepath.Join(dir, "fd"))
		if err != nil {
			continue
		}
		for _, fd := range fds {
			info, err := os.ReadFile(filepath.Join(dir, "fdinfo", fd.Name()))
			if err != nil {
				continue
			}
			writable := false
			for _, line := range strings.Split(string(info), "\n") {
				if strings.HasPrefix(line, "flags:") {
					n, e := strconv.ParseUint(strings.TrimSpace(strings.TrimPrefix(line, "flags:")), 8, 64)
					writable = e == nil && n&3 != 0
					break
				}
			}
			if !writable {
				continue
			}
			if path, err := os.Readlink(filepath.Join(dir, "fd", fd.Name())); err == nil {
				paths = append(paths, nativeWritableFile{Handle: strconv.Itoa(m.PID) + ":" + fd.Name(), Path: path})
			}
		}
	}
	return paths, nil
}
