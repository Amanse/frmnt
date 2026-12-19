package command

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"frmnt/internal/model"
)

// TestProcess acts as a child process without invoking a shell.
func TestProcess(t *testing.T) {
	if os.Getenv("FRMNT_TEST_CHILD") != "1" {
		return
	}
	switch os.Getenv("FRMNT_TEST_MODE") {
	case "env":
		fmt.Fprint(os.Stdout, os.Getenv("FRMNT_TEST_VALUE"))
		fmt.Fprint(os.Stderr, "diagnostic")
		os.Exit(0)
	case "fail":
		fmt.Fprint(os.Stderr, "failure")
		os.Exit(7)
	case "lines":
		fmt.Fprint(os.Stdout, "first\nsecond\rthird\npartial")
		os.Exit(0)
	case "mixed":
		fmt.Fprint(os.Stdout, "out1\nout2")
		fmt.Fprint(os.Stderr, "err1\nerr2\n")
		os.Exit(0)
	case "wait":
		time.Sleep(10 * time.Second)
		os.Exit(0)
	}
	os.Exit(2)
}

func TestExecRunner(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("FRMNT_TEST_VALUE", "original")
	runner := ExecRunner{}
	spec := model.Command{Executable: exe, Args: []string{"-test.run=^TestProcess$"}, Env: map[string]string{"FRMNT_TEST_CHILD": "1", "FRMNT_TEST_MODE": "env", "FRMNT_TEST_VALUE": "override ; $HOME"}}
	result, err := runner.Run(context.Background(), spec)
	if err != nil || string(result.Stdout) != "override ; $HOME" || string(result.Stderr) != "diagnostic" {
		t.Fatalf("%q %q %v", result.Stdout, result.Stderr, err)
	}
	spec.Env["FRMNT_TEST_MODE"] = "fail"
	result, err = runner.Run(context.Background(), spec)
	if err == nil || string(result.Stderr) != "failure" || !strings.Contains(err.Error(), "exit status 7") {
		t.Fatalf("%+v %v", result, err)
	}
	spec.Env["FRMNT_TEST_MODE"] = "wait"
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err = runner.Run(ctx, spec)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
	ctx, cancel = context.WithCancel(context.Background())
	cancel()
	_, err = runner.Run(ctx, spec)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
}

func TestInvalidCommand(t *testing.T) {
	runner := ExecRunner{}
	if _, err := runner.Run(context.Background(), model.Command{Executable: "echo"}); err == nil {
		t.Fatal("relative executable accepted")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, env := range []map[string]string{{"": "x"}, {"A=B": "x"}, {"A": "\x00"}} {
		if _, err := runner.Run(context.Background(), model.Command{Executable: exe, Env: env}); err == nil {
			t.Fatal("invalid environment accepted")
		}
	}
}

func TestCancellationTerminatesDescendants(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err := (ExecRunner{}).Run(ctx, model.Command{Executable: "/bin/sh", Args: []string{"-c", "sleep 2 & wait"}})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("cancellation took %s", elapsed)
	}
}

func TestExecRunnerStreamsLines(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	runner := ExecRunner{}
	spec := model.Command{Executable: exe, Args: []string{"-test.run=^TestProcess$"}, Env: map[string]string{"FRMNT_TEST_CHILD": "1", "FRMNT_TEST_MODE": "lines"}}
	var lines []string
	result, err := runner.RunStream(context.Background(), spec, func(line string) { lines = append(lines, line) })
	if err != nil || string(result.Stdout) != "first\nsecond\rthird\npartial" {
		t.Fatalf("%q %v", result.Stdout, err)
	}
	want := []string{"first", "second", "third", "partial"}
	if strings.Join(lines, "|") != strings.Join(want, "|") {
		t.Fatalf("streamed %q, want %q", lines, want)
	}
}

func TestExecRunnerStreamsStdoutAndStderr(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	spec := model.Command{Executable: exe, Args: []string{"-test.run=^TestProcess$"}, Env: map[string]string{"FRMNT_TEST_CHILD": "1", "FRMNT_TEST_MODE": "mixed"}}
	var lines []string
	result, err := ExecRunner{}.RunStream(context.Background(), spec, func(line string) { lines = append(lines, line) })
	if err != nil || string(result.Stdout) != "out1\nout2" || string(result.Stderr) != "err1\nerr2\n" {
		t.Fatalf("%q %q %v", result.Stdout, result.Stderr, err)
	}
	want := map[string]bool{"out1": true, "out2": true, "err1": true, "err2": true}
	if len(lines) != len(want) {
		t.Fatalf("streamed lines %q, want %v", lines, want)
	}
	for _, line := range lines {
		if !want[line] {
			t.Fatalf("unexpected streamed line %q in %q", line, lines)
		}
	}
}
