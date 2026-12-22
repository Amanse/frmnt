package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"frmnt/internal/cli"
	"frmnt/internal/command"
	"frmnt/internal/releasestore"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if executable, err := os.Executable(); err == nil {
		if actual, err := filepath.EvalSymlinks(executable); err == nil && filepath.Base(actual) == "frmnt-launcher" {
			parent := filepath.Dir(actual)
			root := ""
			if filepath.Base(parent) == "launcher" {
				root = filepath.Dir(parent)
			} else if strings.HasPrefix(filepath.Base(parent), "launcher-") && filepath.Base(filepath.Dir(parent)) == "staging" {
				root = filepath.Dir(filepath.Dir(parent))
			}
			if root == "" {
				fmt.Fprintln(os.Stderr, "invalid frmnt launcher location")
				os.Exit(1)
			}
			code, err := releasestore.RunLauncher(ctx, root, filepath.Base(os.Args[0]), os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				if code == 0 {
					code = 1
				}
			}
			os.Exit(code)
		}
	}
	app := cli.App{Runner: command.ExecRunner{}, In: os.Stdin, Out: os.Stdout, Err: os.Stderr}
	os.Exit(app.Run(ctx, os.Args[1:]))
}
