package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"frmnt/internal/cli"
	"frmnt/internal/command"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	app := cli.App{Runner: command.ExecRunner{}, In: os.Stdin, Out: os.Stdout, Err: os.Stderr}
	os.Exit(app.Run(ctx, os.Args[1:]))
}
