package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"syscall"

	"frmnt/internal/model"
	"frmnt/internal/state"
)

// leaseActive verifies that the process identified by a persisted lease still
// exists with the same start timestamp. A missing process is conclusively
// stale; any uncertain observation is conservatively treated as active.
func (a App) leaseActive(ctx context.Context, lease state.Lease) (bool, error) {
	if lease.Retained {
		return true, nil
	}
	if lease.PID <= 0 || strings.TrimSpace(lease.ProcessStart) == "" {
		return true, nil
	}
	if a.Runner == nil {
		return true, nil
	}
	r, err := a.Runner.Run(ctx, model.Command{
		Executable: "/bin/ps",
		Args:       []string{"-p", fmt.Sprint(lease.PID), "-o", "lstart="},
	})
	if err == nil {
		start := strings.TrimSpace(string(r.Stdout))
		if start == "" {
			return false, nil
		}
		return start == strings.TrimSpace(lease.ProcessStart), nil
	}
	if ctx.Err() != nil {
		return true, ctx.Err()
	}
	if killErr := syscall.Kill(lease.PID, 0); errors.Is(killErr, syscall.ESRCH) {
		return false, nil
	}
	return true, nil
}
