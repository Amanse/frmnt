package releasestore

import (
	"context"
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

// The kernel reports process start time with microsecond precision. This also
// avoids subprocess dependence and locale-sensitive ps output.
func processStart(ctx context.Context, pid int) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if pid <= 0 || pid > 2147483647 {
		return "", errors.New("invalid lease process")
	}
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return "", err
	}
	if info.Proc.P_pid != int32(pid) || info.Proc.P_starttime.Sec <= 0 {
		return "", errors.New("process start identity unavailable")
	}
	return fmt.Sprintf("darwin:%d:%d", info.Proc.P_starttime.Sec, info.Proc.P_starttime.Usec), nil
}
