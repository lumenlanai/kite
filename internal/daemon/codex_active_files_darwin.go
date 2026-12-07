//go:build darwin

package daemon

import (
	"context"
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

func processWritableFiles(pgid int) ([]nativeWritableFile, error) {
	members, err := listProcGroup(pgid)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(members))
	for _, m := range members {
		ids = append(ids, strconv.Itoa(m.PID))
	}
	if len(ids) == 0 {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	out, err := newSysCmd(ctx, "lsof", "-nP", "-a", "-p", strings.Join(ids, ","), "-Ffan").Output()
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 {
			return nil, err
		}
	}
	return parseWritableLSOF(string(out)), nil
}
