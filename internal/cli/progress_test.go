package cli

import (
	"bytes"
	"strings"
	"testing"

	"frmnt/internal/model"
	"frmnt/internal/progress"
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
	if !strings.Contains(text, "\x1b[?25h") {
		t.Fatalf("cursor not restored: %q", text)
	}
}
