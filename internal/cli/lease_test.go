package cli

import (
	"context"
	"errors"
	"os"
	"testing"

	"frmnt/internal/model"
	"frmnt/internal/state"
)

type leaseRunner struct {
	stdout string
	err    error
}

func (r leaseRunner) Run(context.Context, model.Command) (model.Result, error) {
	if r.err != nil {
		return model.Result{}, r.err
	}
	return model.Result{Stdout: []byte(r.stdout)}, nil
}

func TestLeaseActiveUsesProcessStartIdentity(t *testing.T) {
	ctx := context.Background()
	lease := state.Lease{PID: 4242, ProcessStart: "Sun Dec 20 01:02:24 2026"}
	a := App{Runner: leaseRunner{stdout: "Sun Dec 20 01:02:24 2026\n"}}
	if active, err := a.leaseActive(ctx, lease); err != nil || !active {
		t.Fatalf("matching process: active=%t err=%v", active, err)
	}
	a = App{Runner: leaseRunner{stdout: "Mon Dec 21 02:03:04 2026\n"}}
	if active, err := a.leaseActive(ctx, lease); err != nil || active {
		t.Fatalf("reused PID must be stale: active=%t err=%v", active, err)
	}
	a = App{Runner: leaseRunner{stdout: ""}}
	if active, err := a.leaseActive(ctx, lease); err != nil || active {
		t.Fatalf("missing start must be stale: active=%t err=%v", active, err)
	}
}

func TestLeaseActiveTreatsRetainedAsActive(t *testing.T) {
	a := App{Runner: leaseRunner{stdout: ""}}
	active, err := a.leaseActive(context.Background(), state.Lease{PID: 4242, ProcessStart: "gone", Retained: true})
	if err != nil || !active {
		t.Fatalf("retained lease was reaped: active=%t err=%v", active, err)
	}
}

func TestLeaseActiveConservatismAndFallback(t *testing.T) {
	ctx := context.Background()
	a := App{}
	if active, err := a.leaseActive(ctx, state.Lease{}); err != nil || !active {
		t.Fatalf("incomplete lease: active=%t err=%v", active, err)
	}
	if active, err := a.leaseActive(ctx, state.Lease{PID: os.Getpid(), ProcessStart: "x"}); err != nil || !active {
		t.Fatalf("nil runner: active=%t err=%v", active, err)
	}
	// ps failed: fall back to kill(0) for the current live process.
	a = App{Runner: leaseRunner{err: errors.New("ps failed")}}
	if active, err := a.leaseActive(ctx, state.Lease{PID: os.Getpid(), ProcessStart: "x"}); err != nil || !active {
		t.Fatalf("live fallback: active=%t err=%v", active, err)
	}
	// ps failed and PID is absent -> conclusively stale.
	if active, err := a.leaseActive(ctx, state.Lease{PID: 2147483647, ProcessStart: "x"}); err != nil || active {
		t.Fatalf("missing fallback: active=%t err=%v", active, err)
	}
	// ps failed because context was cancelled -> conservatively active with error.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if active, err := a.leaseActive(cancelled, state.Lease{PID: 4242, ProcessStart: "x"}); err == nil || !active {
		t.Fatalf("cancel fallback: active=%t err=%v", active, err)
	}
}
