package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"frmnt/internal/model"
	"frmnt/internal/progress"
	"github.com/charmbracelet/x/ansi"
)

func TestProgressDisplayDrawsAndClears(t *testing.T) {
	var out bytes.Buffer
	d := newProgressDisplay(&out)
	id := model.ID{Kind: model.Formula, Name: "alpha"}
	d.event(progress.Event{Action: "Installing", ID: id, Index: 1, Total: 1})
	d.event(progress.Event{Line: "==> Pouring alpha"})
	d.stop()
	text := out.String()
	if !strings.Contains(text, "[1/1] Installing formula alpha") {
		t.Fatalf("missing header: %q", text)
	}
	if !strings.Contains(text, "==> Pouring alpha") {
		t.Fatalf("missing last line: %q", text)
	}
	if !strings.Contains(text, "█") || !strings.Contains(text, "░") {
		t.Fatalf("missing bar: %q", text)
	}
	if !strings.Contains(text, "\x1b[?25l") || !strings.Contains(text, "\x1b[?25h") {
		t.Fatalf("cursor hide/restore missing: %q", text)
	}
	if !strings.Contains(text, "\x1b[3A") {
		t.Fatalf("panel not cleared with cursor-up: %q", text)
	}
}

func TestProgressDisplayActionCompletionAndLineBeforeAction(t *testing.T) {
	var out bytes.Buffer
	d := newProgressDisplay(&out)
	d.event(progress.Event{Line: "downloading"})
	d.stop()
	text := out.String()
	if !strings.Contains(text, "Working") || !strings.Contains(text, "downloading") {
		t.Fatalf("line without action: %q", text)
	}
	out.Reset()
	d = newProgressDisplay(&out)
	id := model.ID{Kind: model.Formula, Name: "alpha"}
	d.event(progress.Event{Action: "Removing", ID: id, Index: 2, Total: 2})
	d.event(progress.Event{Action: "Removing", ID: id, Index: 2, Total: 2, Done: true})
	d.stop()
	if !strings.Contains(out.String(), "100%") || !strings.Contains(out.String(), "[2/2] Removing formula alpha") {
		t.Fatalf("done frame wrong: %q", out.String())
	}
}

func TestProgressFrameNarrowAndLongDetail(t *testing.T) {
	st := styleSet{color: false}
	id := model.ID{Kind: model.Cask, Name: "very-long-package-name-for-truncation"}
	long := strings.Repeat("native output line ", 40)
	for _, width := range []int{20, 34, 60, 100} {
		lines := progressFrame("Installing", id, 1, 3, 4, false, long, width, st)
		if len(lines) != 3 {
			t.Fatalf("width %d lines %q", width, lines)
		}
		for _, line := range lines {
			if ansi.StringWidth(line) > width {
				t.Fatalf("width %d line wraps (%d): %q", width, ansi.StringWidth(line), line)
			}
		}
	}
}

func TestPulseValueAndCleanProgressLine(t *testing.T) {
	for frame := 0; frame < 72; frame++ {
		v := pulseValue(frame)
		if v < 0 || v > 1 {
			t.Fatalf("pulse %d = %f", frame, v)
		}
	}
	cleaned := cleanProgressLine("\x1b[31mtab\there\x07\r\nnext")
	if cleaned != "tab here next" {
		t.Fatalf("cleaned %q", cleaned)
	}
	long := cleanProgressLine(strings.Repeat("a", 700))
	if len([]rune(long)) != 512 {
		t.Fatalf("long line not truncated: %d", len([]rune(long)))
	}
}

func TestWithProgressDisabledModesAndPlainOutput(t *testing.T) {
	var errOut bytes.Buffer
	a := App{Err: &errOut}
	for _, o := range []options{{JSON: true}, {DryRun: true}, {}} {
		ctx, stop := a.withProgress(context.Background(), o)
		if progress.HasObserver(ctx) {
			t.Fatalf("observer attached for %+v on non-TTY", o)
		}
		stop()
	}
	if errOut.Len() != 0 {
		t.Fatalf("disabled progress wrote output: %q", errOut.String())
	}
}

func TestProgressFrameRespectsNarrowTerminalWidthsAndCompletion(t *testing.T) {
	st := styleSet{color: false}
	id := model.ID{Kind: model.Formula, Name: "alpha"}
	for _, width := range []int{1, 4, 5, 10, 19} {
		lines := progressFrame("Installing", id, 1, 5, 0, false, "native output line", width, st)
		for _, line := range lines {
			if ansi.StringWidth(line) > width {
				t.Fatalf("width %d line wraps (%d): %q", width, ansi.StringWidth(line), line)
			}
		}
	}
	// A completed item before the last package must not show 100%.
	mid := progressFrame("Installing", id, 2, 5, 0, true, "", 80, st)
	if strings.Contains(mid[1], "100%") {
		t.Fatalf("mid-progress done reported 100%%: %q", mid[1])
	}
	last := progressFrame("Installing", id, 5, 5, 0, true, "", 80, st)
	if !strings.Contains(last[1], "100%") {
		t.Fatalf("final completion not 100%%: %q", last[1])
	}
}
