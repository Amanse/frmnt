package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func resetColorEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{"NO_COLOR", "FORCE_COLOR", "CLICOLOR_FORCE"} {
		t.Setenv(key, "")
	}
	t.Setenv("TERM", "xterm-256color")
}

func TestColorEnabledEnvironmentRules(t *testing.T) {
	var buf bytes.Buffer
	if colorEnabled(&buf) {
		t.Fatal("plain buffer must not enable color")
	}
	resetColorEnv(t)
	t.Setenv("FORCE_COLOR", "1")
	if !colorEnabled(&buf) {
		t.Fatal("FORCE_COLOR did not enable color")
	}
	t.Setenv("FORCE_COLOR", "0")
	t.Setenv("CLICOLOR_FORCE", "1")
	if !colorEnabled(&buf) {
		t.Fatal("CLICOLOR_FORCE did not enable color")
	}
	t.Setenv("NO_COLOR", "1")
	if colorEnabled(&buf) {
		t.Fatal("NO_COLOR did not disable color")
	}
	resetColorEnv(t)
	t.Setenv("TERM", "dumb")
	t.Setenv("FORCE_COLOR", "1")
	if colorEnabled(&buf) {
		t.Fatal("TERM=dumb did not disable color")
	}
}

func TestStyleHelpers(t *testing.T) {
	plain := styleSet{}
	colored := styleSet{color: true}
	if plain.bold("x") != "x" || plain.paint(ansiRed, "") != "" {
		t.Fatal("plain style wrapped output")
	}
	if got := colored.bold("x"); got != "\x1b[1mx\x1b[0m" {
		t.Fatalf("bold: %q", got)
	}
	if got := colored.operationStatus("complete"); !strings.Contains(got, ansiGreen) {
		t.Fatalf("complete status: %q", got)
	}
	if got := colored.operationStatus("failed"); !strings.Contains(got, ansiRed) {
		t.Fatalf("failed status: %q", got)
	}
	if got := colored.operationStatus("planned"); !strings.Contains(got, ansiAmber) {
		t.Fatalf("planned status: %q", got)
	}
	if plural(1, "package", "packages") != "1 package" || plural(2, "package", "packages") != "2 packages" {
		t.Fatal("plural mismatch")
	}
	if capitalize("") != "" || capitalize("install") != "Install" {
		t.Fatal("capitalize mismatch")
	}
}

func TestHelpAndVersionFormatting(t *testing.T) {
	resetColorEnv(t)
	t.Setenv("NO_COLOR", "1")
	var out, errOut bytes.Buffer
	a := App{Out: &out, Err: &errOut}
	if code := a.Run(context.Background(), []string{"help"}); code != 0 {
		t.Fatalf("help code=%d", code)
	}
	if strings.Contains(out.String(), "\x1b[") || !strings.Contains(out.String(), "store [init|status]") || !strings.Contains(out.String(), "frmnt") {
		t.Fatalf("plain help unexpected: %q", out.String())
	}
	out.Reset()
	if code := a.Run(context.Background(), []string{"version"}); code != 0 || strings.Contains(out.String(), "\x1b[") || !strings.Contains(out.String(), Version) {
		t.Fatalf("plain version unexpected: %q", out.String())
	}
	resetColorEnv(t)
	t.Setenv("FORCE_COLOR", "1")
	out.Reset()
	if code := a.Run(context.Background(), []string{"help"}); code != 0 || !strings.Contains(out.String(), "\x1b[") {
		t.Fatalf("colored help missing ANSI: %q", out.String())
	}
	out.Reset()
	if code := a.Run(context.Background(), []string{"version"}); code != 0 || !strings.Contains(out.String(), "\x1b[") {
		t.Fatalf("colored version missing ANSI: %q", out.String())
	}
}
