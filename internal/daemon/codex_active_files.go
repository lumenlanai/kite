package daemon

import "strings"

// Handle identifies an open writer in this PTY's process tree, independently
// of the path. Codex can retain the previous conversation's writable handle.
type nativeWritableFile struct {
	Handle string
	Path   string
}

func parseWritableLSOF(out string) []nativeWritableFile {
	var files []nativeWritableFile
	var pid, fd string
	write := false
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		switch line[0] {
		case 'p':
			pid, fd, write = line[1:], "", false
		case 'f':
			fd, write = line[1:], false
		case 'a':
			write = line[1:] == "w" || line[1:] == "u"
		case 'n':
			if write && pid != "" && fd != "" {
				files = append(files, nativeWritableFile{Handle: pid + ":" + fd, Path: line[1:]})
			}
		}
	}
	return files
}

func codexActiveWriter(files []nativeWritableFile, workspace, current string, previous map[string]string, detached bool) (string, map[string]string, error) {
	observed := map[string]string{}
	paths, opened := map[string]struct{}{}, map[string]struct{}{}
	for _, file := range files {
		path, err := codexActiveRollout([]string{file.Path}, workspace)
		if err != nil || path == "" {
			continue
		}
		if file.Handle == "" {
			return "", observed, errCodexRolloutAmbiguous
		}
		observed[file.Handle] = path
		paths[path] = struct{}{}
		if previous[file.Handle] != path {
			opened[path] = struct{}{}
		}
	}
	if len(paths) == 1 {
		for path := range paths {
			return path, observed, nil
		}
	}
	// A unique newly opened main-thread writer proves the native switch even
	// when Codex keeps the old writer open. Stable retained handles never toggle
	// the binding back. Initial/ambiguous sets do not establish a conversation.
	if current != "" && len(opened) == 1 {
		for path := range opened {
			return path, observed, nil
		}
	}
	if _, present := paths[current]; present && len(opened) == 0 && !detached {
		return current, observed, nil
	}
	if len(paths) == 0 {
		return "", observed, nil
	}
	return "", observed, errCodexRolloutAmbiguous
}
