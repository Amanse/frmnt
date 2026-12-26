// Package command executes explicit child processes without a shell.
package command

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"frmnt/internal/model"
)

// ExecRunner runs commands with inherited environment and explicit overrides.
type ExecRunner struct{ Dir string }

var _ model.Runner = ExecRunner{}

// Run executes a command and buffers stdout and stderr.
func (r ExecRunner) Run(ctx context.Context, spec model.Command) (model.Result, error) {
	return r.run(ctx, spec, nil)
}

// RunStream executes a command like Run, additionally reporting each complete
// stdout or stderr line to onLine as it arrives. Output splitting treats both
// newline and carriage return as line boundaries so native progress output
// updates the reported line instead of growing without bound.
func (r ExecRunner) RunStream(ctx context.Context, spec model.Command, onLine func(string)) (model.Result, error) {
	return r.run(ctx, spec, onLine)
}

func (r ExecRunner) run(ctx context.Context, spec model.Command, onLine func(string)) (model.Result, error) {
	if !filepath.IsAbs(spec.Executable) {
		return model.Result{}, fmt.Errorf("executable must be absolute")
	}
	cmd := exec.CommandContext(ctx, spec.Executable, spec.Args...)
	cmd.Dir = r.Dir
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
	env := cmd.Environ()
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
	var streams []*lineStream
	if onLine == nil {
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
	} else {
		// Serialize callbacks because stdout and stderr are copied by
		// separate goroutines.
		var mu sync.Mutex
		callback := func(line string) {
			mu.Lock()
			defer mu.Unlock()
			onLine(line)
		}
		outStream := &lineStream{onLine: callback}
		errStream := &lineStream{onLine: callback}
		streams = []*lineStream{outStream, errStream}
		cmd.Stdout = io.MultiWriter(&stdout, outStream)
		cmd.Stderr = io.MultiWriter(&stderr, errStream)
	}
	err := cmd.Run()
	for _, stream := range streams {
		stream.Flush()
	}
	result := model.Result{Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}
	if err != nil {
		if ctx.Err() != nil {
			return result, fmt.Errorf("run %s: %w", spec.Executable, ctx.Err())
		}
		return result, fmt.Errorf("run %s: %w", spec.Executable, err)
	}
	return result, nil
}

// lineStream splits a byte stream into lines for live progress updates while
// preserving the complete bytes in the destination buffer.
type lineStream struct {
	pending []byte
	onLine  func(string)
}

func (s *lineStream) Write(p []byte) (int, error) {
	for _, b := range p {
		if b == '\n' || b == '\r' {
			s.emit()
			continue
		}
		s.pending = append(s.pending, b)
	}
	return len(p), nil
}

func (s *lineStream) Flush() {
	if len(s.pending) > 0 {
		s.emit()
	}
}

func (s *lineStream) emit() {
	line := strings.TrimSpace(string(s.pending))
	s.pending = s.pending[:0]
	if line == "" {
		return
	}
	// Avoid retaining an unbounded partial line from a chatty malformed tool.
	if len(line) > 4096 {
		line = line[len(line)-4096:]
	}
	if s.onLine != nil {
		s.onLine(line)
	}
}
