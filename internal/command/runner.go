// Package command executes explicit child processes without a shell.
package command

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"frmnt/internal/model"
)

// ExecRunner runs commands with inherited environment and explicit overrides.
type ExecRunner struct{}

var _ model.Runner = ExecRunner{}

func (ExecRunner) Run(ctx context.Context, spec model.Command) (model.Result, error) {
	if !filepath.IsAbs(spec.Executable) {
		return model.Result{}, fmt.Errorf("executable must be absolute")
	}
	cmd := exec.CommandContext(ctx, spec.Executable, spec.Args...)
	// Commands are noninteractive. Give each one its own process group so
	// cancellation also terminates children that inherit our output pipes.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if err == syscall.ESRCH {
			return os.ErrProcessDone
		}
		return err
	}
	// Bound pipe draining if a descendant outlives the direct child.
	cmd.WaitDelay = 500 * time.Millisecond
	env := os.Environ()
	for key, value := range spec.Env {
		if key == "" || strings.ContainsAny(key, "=\x00") || strings.ContainsRune(value, '\x00') {
			return model.Result{}, fmt.Errorf("invalid environment override %q", key)
		}
		prefix := key + "="
		filtered := env[:0]
		for _, entry := range env {
			if !strings.HasPrefix(entry, prefix) {
				filtered = append(filtered, entry)
			}
		}
		env = append(filtered, prefix+value)
	}
	sort.Strings(env)
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	result := model.Result{Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}
	if err != nil {
		if ctx.Err() != nil {
			return result, fmt.Errorf("run %s: %w", spec.Executable, ctx.Err())
		}
		return result, fmt.Errorf("run %s: %w", spec.Executable, err)
	}
	return result, nil
}
