package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"frmnt/internal/model"
	"frmnt/internal/progress"
	"github.com/charmbracelet/x/ansi"
)

func TestProgressDisplayDrawsAndClears(t *testing.T) {
	var out bytes.Buffer
	d := newProgressDisplay(&out)
	id := model.ID{Kind: model.Formula, Name: "alpha"}
	d.event(progress.Event{Action: "Installing", ID: id, Index: 1, Total: 1})
	d.event(progress.Event{Line: "==> Pouring alpha--1.0.arm64_sonoma.bottle.tar.gz"})
	d.stop()
	text := out.String()
	if !strings.Contains(text, "[0/1") || !strings.Contains(text, "Installing formula alpha") {
		t.Fatalf("missing Nix-style header: %q", text)
	}
	if !strings.Contains(text, "pour") || !strings.Contains(text, "alpha--1.0.arm64_sonoma.bottle.tar.gz") {
		t.Fatalf("missing parsed last line: %q", text)
	}
	// Never renders an oscillating block bar or percentage.
	if strings.Contains(text, "█") || strings.Contains(text, "░") {
		t.Fatalf("legacy block bar leaked into output: %q", text)
	}
	if !strings.Contains(text, "\x1b[?25l") || !strings.Contains(text, "\x1b[?25h") {
		t.Fatalf("cursor hide/restore missing: %q", text)
	}
	if !strings.Contains(text, "\x1b[2A") {
		t.Fatalf("2-line panel not cleared with cursor-up: %q", text)
	}
}

func TestProgressCountersAreMonotonicWhenItemsAreDiscovered(t *testing.T) {
	var out bytes.Buffer
	d := newProgressDisplay(&out)
	defer d.stop()

	base := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	d.mu.Lock()
	d.now = func() time.Time { return base.Add(4 * time.Second) }
	d.startedAt = base
	d.mu.Unlock()

	a := model.ID{Kind: model.Formula, Name: "ffmpeg"}
	b := model.ID{Kind: model.Formula, Name: "ripgrep"}

	// Start 1 of 2 -> [0/2]
	d.event(progress.Event{Action: "Installing", ID: a, Index: 1, Total: 2})
	snap := d.snapshotLocked()
	if snap.completed != 0 || snap.total != 2 || snap.done {
		t.Fatalf("after start 1/2: %+v", snap)
	}

	// Discover dependencies & stream fetch/pour lines; duplicate dependency list
	// line must not double-count deps.
	d.event(progress.Event{Line: "==> Fetching dependencies for ffmpeg: aom, dav1d, lame, x264"})
	d.event(progress.Event{Line: "==> Installing dependencies for ffmpeg: aom, dav1d, lame, x264"})
	d.event(progress.Event{Line: "==> Fetching aom"})
	d.event(progress.Event{Line: "==> Fetching aom"}) // duplicate ignored
	d.event(progress.Event{Line: "==> Fetching dav1d"})
	d.event(progress.Event{Line: "==> Pouring aom--3.12.0.arm64_sonoma.bottle.tar.gz"})
	snap = d.snapshotLocked()
	if snap.deps != 4 || snap.fetched != 2 || snap.poured != 1 {
		t.Fatalf("unexpected sub-step counters: %+v", snap)
	}

	// Complete 1 of 2 -> [1/2] (still not done because 1 < 2)
	d.event(progress.Event{Action: "Installing", ID: a, Index: 1, Total: 2, Done: true})
	snap = d.snapshotLocked()
	if snap.completed != 1 || snap.total != 2 || snap.done {
		t.Fatalf("after done 1/2: %+v", snap)
	}

	// Newly discovered items increase total to 5; completed stays at 1 (never drops).
	d.event(progress.Event{Action: "Installing", ID: b, Index: 2, Total: 5})
	snap = d.snapshotLocked()
	if snap.completed != 1 || snap.total != 5 || snap.done {
		t.Fatalf("after discovery 2/5: %+v", snap)
	}
	// Stale smaller total cannot shrink total either.
	d.event(progress.Event{Action: "Installing", ID: b, Index: 2, Total: 3, Done: true})
	snap = d.snapshotLocked()
	if snap.completed != 2 || snap.total != 5 || snap.done {
		t.Fatalf("total shrank or completed regressed: %+v", snap)
	}

	// Switching action phase resets cleanly for the new phase.
	d.event(progress.Event{Action: "Removing", ID: b, Index: 1, Total: 1})
	snap = d.snapshotLocked()
	if snap.action != "Removing" || snap.completed != 0 || snap.total != 1 || snap.deps != 0 || snap.fetched != 0 {
		t.Fatalf("phase switch did not reset counters: %+v", snap)
	}
	d.event(progress.Event{Action: "Removing", ID: b, Index: 1, Total: 1, Done: true})
	snap = d.snapshotLocked()
	if snap.completed != 1 || snap.total != 1 || !snap.done {
		t.Fatalf("final completion state wrong: %+v", snap)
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
	got := out.String()
	if !strings.Contains(got, "✓") || !strings.Contains(got, "[2/2]") || !strings.Contains(got, "Removing formula alpha") {
		t.Fatalf("done frame wrong: %q", got)
	}
}

func TestParseNativeProgressLineHandlesBrewCurlAndUntrustedInput(t *testing.T) {
	p := parseNativeProgressLine("########## 42.3%")
	if p.stage != "download" || p.text != "42.3%" {
		t.Fatalf("curl bar parse: %+v", p)
	}
	p = parseNativeProgressLine("Already downloaded: /Users/me/Library/Caches/Homebrew/downloads/abc--jq--1.8.2.bottle.tar.gz")
	if p.stage != "cached" || p.text != "abc--jq--1.8.2.bottle.tar.gz" {
		t.Fatalf("cached parse: %+v", p)
	}
	p = parseNativeProgressLine("🍺  /opt/homebrew/Cellar/jq/1.8.2: 19 files, 1.4MB")
	if p.stage != "done" || !strings.Contains(p.text, "/opt/homebrew/Cellar/jq/1.8.2") {
		t.Fatalf("beer done parse: %+v", p)
	}
	p = parseNativeProgressLine("==> Uninstalling /opt/homebrew/Cellar/jq/1.8.2...")
	if p.stage != "remove" || p.kind != metricRemove {
		t.Fatalf("uninstall parse: %+v", p)
	}
	p = parseNativeProgressLine("plain custom malt output")
	if p.stage != "" || p.text != "plain custom malt output" {
		t.Fatalf("plain fallback parse: %+v", p)
	}

	cleaned := cleanProgressLine("\x1b[31mtab\there\x07\r\n\u202enext")
	if cleaned != "tab here next" {
		t.Fatalf("cleaned %q", cleaned)
	}
	long := cleanProgressLine(strings.Repeat("a", 700))
	if len([]rune(long)) != 512 {
		t.Fatalf("long line not truncated: %d", len([]rune(long)))
	}
}

func TestProgressFrameWidthsNarrowAndNormal(t *testing.T) {
	st := styleSet{color: true}
	snap := progressSnapshot{
		action:    "Installing",
		id:        model.ID{Kind: model.Cask, Name: "very-long-package-name-for-truncation"},
		completed: 1,
		total:     3,
		deps:      4,
		fetched:   3,
		poured:    2,
		stage:     "pour",
		line:      strings.Repeat("native output line ", 40),
		frame:     2,
		elapsed:   65 * time.Second,
	}

	// Narrow widths collapse cleanly to 1 Nix-style line without wrapping.
	for _, width := range []int{1, 4, 10, 20, 34, 51} {
		lines := progressFrame(snap, width, st)
		if len(lines) != 1 {
			t.Fatalf("narrow width %d returned %d lines, want 1", width, len(lines))
		}
		if w := ansi.StringWidth(lines[0]); w > width {
			t.Fatalf("width %d line wraps (%d): %q", width, w, ansi.Strip(lines[0]))
		}
	}

	// Normal widths render 2 crisp lines with zero overflow and elapsed clock.
	for _, width := range []int{52, 68, 80, 100, 130} {
		lines := progressFrame(snap, width, st)
		if len(lines) != 2 {
			t.Fatalf("width %d returned %d lines, want 2", width, len(lines))
		}
		for i, line := range lines {
			if w := ansi.StringWidth(line); w > width {
				t.Fatalf("width %d line %d wraps (%d): %q", width, i, w, ansi.Strip(line))
			}
		}
	}

	// Verify elapsed clock and Nix sub-counters appear on spacious width.
	wide := progressFrame(snap, 100, styleSet{color: false})
	if !strings.Contains(wide[0], "[1/3 · +4 deps · ↓3 · ◈2]") || !strings.Contains(wide[0], "1:05") {
		t.Fatalf("wide header unexpected: %q", wide[0])
	}
	if !strings.Contains(wide[1], "╰─ pour  native output line") {
		t.Fatalf("wide detail unexpected: %q", wide[1])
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
