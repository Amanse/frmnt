package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"frmnt/internal/model"
	"frmnt/internal/progress"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/term"
)

var progressSpinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// withProgress attaches a live terminal progress display to ctx. Buffered,
// JSON, redirected or dumb-terminal output stays untouched.
func (a App) withProgress(ctx context.Context, o options) (context.Context, func()) {
	if o.JSON || o.DryRun || !isTTY(a.Err) || strings.EqualFold(os.Getenv("TERM"), "dumb") {
		return ctx, func() {}
	}
	display := newProgressDisplay(a.Err)
	ctx = progress.WithObserver(ctx, display.event)
	return ctx, display.stop
}

// progressSnapshot is an immutable render input for progressFrame.
type progressSnapshot struct {
	action    string
	id        model.ID
	completed int
	total     int
	deps      int
	fetched   int
	poured    int
	removed   int
	stage     string
	line      string
	frame     int
	elapsed   time.Duration
	done      bool
}

type progressDisplay struct {
	mu        sync.Mutex
	out       io.Writer
	styles    styleSet
	now       func() time.Time
	startedAt time.Time
	action    string
	id        model.ID
	completed int
	total     int
	deps      int
	fetched   int
	poured    int
	removed   int
	seenDeps  map[string]bool
	seenFetch map[string]bool
	seenPour  map[string]bool
	seenRem   map[string]bool
	stage     string
	line      string
	active    bool
	done      bool
	frame     int
	rendered  int
	hidden    bool
	stopOnce  sync.Once
	stopCh    chan struct{}
	doneCh    chan struct{}
}

func newProgressDisplay(out io.Writer) *progressDisplay {
	now := time.Now
	d := &progressDisplay{
		out:       out,
		styles:    newStyles(out),
		now:       now,
		startedAt: now(),
		seenDeps:  make(map[string]bool),
		seenFetch: make(map[string]bool),
		seenPour:  make(map[string]bool),
		seenRem:   make(map[string]bool),
		stopCh:    make(chan struct{}),
		doneCh:    make(chan struct{}),
	}
	go d.tick()
	return d
}

func (d *progressDisplay) tick() {
	defer close(d.doneCh)
	ticker := time.NewTicker(80 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-d.stopCh:
			return
		case <-ticker.C:
			d.mu.Lock()
			if d.active && !d.done {
				d.frame = (d.frame + 1) % len(progressSpinnerFrames)
				d.renderLocked()
			}
			d.mu.Unlock()
		}
	}
}

func (d *progressDisplay) resetPhaseLocked(action string) {
	d.action = action
	d.completed = 0
	d.total = 0
	d.deps = 0
	d.fetched = 0
	d.poured = 0
	d.removed = 0
	clear(d.seenDeps)
	clear(d.seenFetch)
	clear(d.seenPour)
	clear(d.seenRem)
	d.stage = ""
	d.line = ""
	d.startedAt = d.now()
}

func (d *progressDisplay) event(ev progress.Event) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if ev.Line != "" {
		if !d.active {
			d.startedAt = d.now()
		}
		d.applyLineLocked(ev.Line)
		d.active = true
		d.renderLocked()
		return
	}
	if ev.Action != "" {
		actionChanged := ev.Action != d.action
		if actionChanged {
			d.resetPhaseLocked(ev.Action)
		}
		d.id = ev.ID
		// Monotonic Nix-style progress: completed never decreases within a
		// phase, and total only grows as additional items are discovered.
		if ev.Done {
			if ev.Index > d.completed {
				d.completed = ev.Index
			} else if ev.Total == 0 && d.total == 0 {
				d.done = true
			}
		} else if ev.Index > 1 && ev.Index-1 > d.completed {
			d.completed = ev.Index - 1
		}
		if ev.Total > d.total {
			d.total = ev.Total
		}
		if d.completed > d.total {
			d.total = d.completed
		}
		if !ev.Done {
			d.stage = ""
			d.line = ""
		}
		d.active = true
		d.done = ev.Done && (d.total == 0 || d.completed >= d.total)
		d.renderLocked()
		return
	}
	if ev.Done {
		if d.total > 0 && d.completed < d.total {
			d.completed = d.total
		}
		d.done = true
		d.renderLocked()
	}
}

func (d *progressDisplay) applyLineLocked(raw string) {
	parsed := parseNativeProgressLine(raw)
	if parsed.text == "" {
		return
	}
	for _, dep := range parsed.deps {
		if !d.seenDeps[dep] {
			d.seenDeps[dep] = true
			d.deps++
		}
	}
	switch parsed.kind {
	case metricFetch:
		if parsed.key == "" || !d.seenFetch[parsed.key] {
			if parsed.key != "" {
				d.seenFetch[parsed.key] = true
			}
			d.fetched++
		}
	case metricPour:
		if parsed.key == "" || !d.seenPour[parsed.key] {
			if parsed.key != "" {
				d.seenPour[parsed.key] = true
			}
			d.poured++
		}
	case metricRemove:
		if parsed.key == "" || !d.seenRem[parsed.key] {
			if parsed.key != "" {
				d.seenRem[parsed.key] = true
			}
			d.removed++
		}
	}
	d.stage = parsed.stage
	d.line = parsed.text
}

func (d *progressDisplay) stop() {
	d.stopOnce.Do(func() { close(d.stopCh) })
	<-d.doneCh
	d.mu.Lock()
	defer d.mu.Unlock()
	d.clearLocked()
}

func (d *progressDisplay) snapshotLocked() progressSnapshot {
	elapsed := d.now().Sub(d.startedAt)
	if elapsed < 0 {
		elapsed = 0
	}
	return progressSnapshot{
		action:    d.action,
		id:        d.id,
		completed: d.completed,
		total:     d.total,
		deps:      d.deps,
		fetched:   d.fetched,
		poured:    d.poured,
		removed:   d.removed,
		stage:     d.stage,
		line:      d.line,
		frame:     d.frame,
		elapsed:   elapsed,
		done:      d.done,
	}
}

func (d *progressDisplay) renderLocked() {
	if !d.active {
		return
	}
	lines := progressFrame(d.snapshotLocked(), terminalWidth(d.out), d.styles)
	var b strings.Builder
	if d.rendered > 0 {
		fmt.Fprintf(&b, "\x1b[%dA\r\x1b[J", d.rendered)
	}
	if !d.hidden {
		b.WriteString("\x1b[?25l")
		d.hidden = true
	}
	for _, line := range lines {
		b.WriteString(line)
		b.WriteByte('\n')
	}
	_, _ = io.WriteString(d.out, b.String())
	d.rendered = len(lines)
}

func (d *progressDisplay) clearLocked() {
	if d.rendered > 0 {
		fmt.Fprintf(d.out, "\x1b[%dA\r\x1b[J", d.rendered)
		d.rendered = 0
	}
	if d.hidden {
		_, _ = io.WriteString(d.out, "\x1b[?25h")
		d.hidden = false
	}
}

func terminalWidth(w io.Writer) int {
	if f, ok := w.(*os.File); ok {
		if width, _, err := term.GetSize(f.Fd()); err == nil && width > 0 {
			return width
		}
	}
	if raw := strings.TrimSpace(os.Getenv("COLUMNS")); raw != "" {
		var width int
		if _, err := fmt.Sscanf(raw, "%d", &width); err == nil && width > 0 {
			return width
		}
	}
	return 100
}

// cleanProgressLine sanitizes untrusted native command output for single-line
// terminal rendering: strips ANSI sequences, control characters, and bidi
// formatting overrides, collapses whitespace, and caps length at 512 runes.
func cleanProgressLine(line string) string {
	line = ansi.Strip(line)
	line = strings.Map(func(r rune) rune {
		switch {
		case r == '\t' || r == '\n' || r == '\r':
			return ' '
		case unicode.IsControl(r):
			return -1
		case unicode.Is(unicode.Cf, r) && r != '\u200c' && r != '\u200d':
			return -1
		default:
			return r
		}
	}, line)
	line = strings.Join(strings.Fields(line), " ")
	if runes := []rune(line); len(runes) > 512 {
		line = string(runes[:512])
	}
	return line
}

type progressMetric uint8

const (
	metricNone progressMetric = iota
	metricFetch
	metricPour
	metricRemove
)

type parsedProgressLine struct {
	stage string
	text  string
	kind  progressMetric
	key   string
	deps  []string
}

func parseNativeProgressLine(raw string) parsedProgressLine {
	clean := cleanProgressLine(raw)
	if clean == "" {
		return parsedProgressLine{}
	}
	// Turn raw curl ASCII progress bars ("####### 42.3%") into a tidy download
	// indicator instead of letting ASCII hashes clutter the last line.
	if pct, ok := parseCurlPercentLine(clean); ok {
		return parsedProgressLine{stage: "download", text: pct}
	}
	if rest, ok := strings.CutPrefix(clean, "==> "); ok {
		rest = strings.TrimSpace(rest)
		if rest == "" {
			return parsedProgressLine{}
		}
		if deps, summary, ok := parseBrewDependencyList(rest); ok {
			return parsedProgressLine{stage: "deps", text: summary, deps: deps}
		}
		switch {
		case strings.HasPrefix(rest, "Fetching downloads for:"):
			target := strings.TrimSpace(strings.TrimPrefix(rest, "Fetching downloads for:"))
			return parsedProgressLine{stage: "fetch", text: target}
		case strings.HasPrefix(rest, "Fetching "):
			what := strings.TrimSpace(strings.TrimPrefix(rest, "Fetching "))
			return parsedProgressLine{stage: "fetch", text: what, kind: metricFetch, key: normalizeMetricKey(what)}
		case strings.HasPrefix(rest, "Downloading "):
			what := strings.TrimSpace(strings.TrimPrefix(rest, "Downloading "))
			return parsedProgressLine{stage: "download", text: what}
		case strings.HasPrefix(rest, "Pouring "):
			what := strings.TrimSpace(strings.TrimPrefix(rest, "Pouring "))
			return parsedProgressLine{stage: "pour", text: what, kind: metricPour, key: normalizeMetricKey(what)}
		case strings.HasPrefix(rest, "Installing "):
			what := strings.TrimSpace(strings.TrimPrefix(rest, "Installing "))
			return parsedProgressLine{stage: "install", text: what}
		case strings.HasPrefix(rest, "Moving App ") || strings.HasPrefix(rest, "Linking "):
			return parsedProgressLine{stage: "link", text: rest, kind: metricPour, key: normalizeMetricKey(rest)}
		case strings.HasPrefix(rest, "Uninstalling ") || strings.HasPrefix(rest, "Removing ") || strings.HasPrefix(rest, "Purging "):
			return parsedProgressLine{stage: "remove", text: rest, kind: metricRemove, key: normalizeMetricKey(rest)}
		default:
			return parsedProgressLine{stage: "step", text: rest}
		}
	}
	if rest, ok := strings.CutPrefix(clean, "🍺"); ok {
		return parsedProgressLine{stage: "done", text: strings.TrimSpace(rest)}
	}
	if rest, ok := strings.CutPrefix(clean, "Already downloaded: "); ok {
		rest = strings.TrimSpace(rest)
		if base := filepath.Base(rest); base != "" && base != "." && base != "/" {
			rest = base
		}
		return parsedProgressLine{stage: "cached", text: rest}
	}
	if rest, ok := strings.CutPrefix(clean, "Warning: "); ok {
		return parsedProgressLine{stage: "warn", text: strings.TrimSpace(rest)}
	}
	return parsedProgressLine{text: clean}
}

func parseBrewDependencyList(rest string) (deps []string, summary string, ok bool) {
	var body string
	switch {
	case strings.HasPrefix(rest, "Fetching dependencies for "):
		body = strings.TrimPrefix(rest, "Fetching dependencies for ")
	case strings.HasPrefix(rest, "Installing dependencies for "):
		body = strings.TrimPrefix(rest, "Installing dependencies for ")
	default:
		return nil, "", false
	}
	_, list, found := strings.Cut(body, ":")
	if !found {
		return nil, "", false
	}
	for _, item := range strings.Split(list, ",") {
		name := strings.TrimSpace(item)
		if name != "" {
			deps = append(deps, name)
		}
	}
	if len(deps) == 0 {
		return nil, "", false
	}
	return deps, strings.TrimSpace(body), true
}

func normalizeMetricKey(s string) string {
	s = strings.TrimSpace(s)
	if before, _, ok := strings.Cut(s, "--"); ok && before != "" {
		return strings.ToLower(strings.TrimSpace(before))
	}
	return strings.ToLower(s)
}

func parseCurlPercentLine(s string) (string, bool) {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return "", false
	}
	last := fields[len(fields)-1]
	if !strings.HasSuffix(last, "%") || len(last) < 2 {
		return "", false
	}
	num := strings.TrimSuffix(last, "%")
	digits := false
	for _, r := range num {
		if r >= '0' && r <= '9' {
			digits = true
		} else if r != '.' {
			return "", false
		}
	}
	if !digits {
		return "", false
	}
	// Ensure preceding tokens are only curl bar glyphs (#, O, -, =).
	for _, tok := range fields[:len(fields)-1] {
		for _, r := range tok {
			if r != '#' && r != 'O' && r != '-' && r != '=' {
				return "", false
			}
		}
	}
	return last, true
}

func formatElapsed(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	totalSec := int(d / time.Second)
	mins := totalSec / 60
	secs := totalSec % 60
	return fmt.Sprintf("%d:%02d", mins, secs)
}

func renderStageTag(stage string, st styleSet) string {
	switch stage {
	case "deps":
		return st.paint(ansiFlamingo, "deps")
	case "fetch":
		return st.paint(ansiSky, "fetch")
	case "download":
		return st.paint(ansiSky, "download")
	case "cached":
		return st.paint(ansiTeal, "cached")
	case "pour":
		return st.paint(ansiPink, "pour")
	case "install":
		return st.paint(ansiPink, "install")
	case "link":
		return st.paint(ansiTeal, "link")
	case "remove":
		return st.paint(ansiCoral, "remove")
	case "done":
		return st.paint(ansiMint, "done")
	case "warn":
		return st.paint(ansiYellow, "warn")
	case "step":
		return st.paint(ansiMauve, "step")
	default:
		return ""
	}
}

func renderCounterBracket(snap progressSnapshot, includeSub bool, st styleSet) string {
	var parts []string
	if snap.total > 0 {
		parts = append(parts, st.paint(ansiPinkBold, fmt.Sprintf("%d/%d", snap.completed, snap.total)))
	}
	if includeSub {
		if snap.deps > 0 {
			parts = append(parts, st.paint(ansiFlamingo, fmt.Sprintf("+%d deps", snap.deps)))
		}
		if snap.fetched > 0 {
			parts = append(parts, st.paint(ansiSky, fmt.Sprintf("↓%d", snap.fetched)))
		}
		if snap.poured > 0 {
			parts = append(parts, st.paint(ansiTeal, fmt.Sprintf("◈%d", snap.poured)))
		}
		if snap.removed > 0 {
			parts = append(parts, st.paint(ansiCoral, fmt.Sprintf("−%d", snap.removed)))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	sep := st.paint(ansiFaint, " · ")
	return st.paint(ansiFaint, "[") + strings.Join(parts, sep) + st.paint(ansiFaint, "]")
}

// progressFrame builds a Nix-flakes-inspired, strictly monotonic progress view
// with Catppuccin Mocha pink accents. It never draws a shrinking bar or fake
// percentage, and guarantees every returned line fits within width cells.
func progressFrame(snap progressSnapshot, width int, st styleSet) []string {
	if width < 1 {
		width = 1
	}
	action := snap.action
	if action == "" {
		action = "Working"
	}

	var lead string
	if snap.done {
		lead = st.paint(ansiMint, "✓")
	} else {
		idx := snap.frame % len(progressSpinnerFrames)
		if idx < 0 {
			idx = -idx
		}
		lead = st.paint(ansiPinkBold, progressSpinnerFrames[idx])
	}

	detail := cleanProgressLine(snap.line)
	stageTag := renderStageTag(snap.stage, st)

	// Compact single-line Nix-flakes form on narrow terminals:
	// "⠋ [1/3] Installing ripgrep: pour ripgrep--14.1.1…"
	if width < 52 {
		bracket := renderCounterBracket(snap, false, st)
		var head strings.Builder
		head.WriteString(lead)
		if bracket != "" {
			head.WriteByte(' ')
			head.WriteString(bracket)
		}
		head.WriteByte(' ')
		head.WriteString(st.bold(action))
		if snap.id.Name != "" {
			head.WriteByte(' ')
			head.WriteString(st.paint(ansiRosewater, snap.id.Name))
		}
		if detail != "" {
			head.WriteString(st.paint(ansiFaint, ": "))
			if stageTag != "" {
				head.WriteString(stageTag)
				head.WriteByte(' ')
			}
			head.WriteString(st.paint(ansiSubtext, detail))
		}
		return []string{ansi.Truncate(head.String(), width, "…")}
	}

	// Normal terminals (>= 52 cols): crisp 2-line Nix-flakes activity ticker
	// Line 1: ⠋ [1/3 · +4 deps · ↓3 ◈2] Installing formula ffmpeg          0:04
	// Line 2:   ╰─ pour  dav1d--1.5.1.arm64_sonoma.bottle.tar.gz
	bracket := renderCounterBracket(snap, width >= 68, st)
	var left strings.Builder
	left.WriteString(lead)
	if bracket != "" {
		left.WriteByte(' ')
		left.WriteString(bracket)
	}
	left.WriteByte(' ')
	left.WriteString(st.bold(action))
	if snap.id.Name != "" {
		left.WriteByte(' ')
		left.WriteString(st.kindCatppuccin(snap.id.Kind))
		left.WriteByte(' ')
		left.WriteString(st.paint(ansiRosewater, snap.id.Name))
	}

	right := st.paint(ansiOverlay, formatElapsed(snap.elapsed))
	header := left.String()
	lw, rw := ansi.StringWidth(header), ansi.StringWidth(right)
	if lw+rw+2 <= width {
		header = header + strings.Repeat(" ", width-lw-rw) + right
	} else {
		header = ansi.Truncate(header, width, "…")
	}

	prefix := "  " + st.paint(ansiFaint, "╰─ ")
	prefixW := ansi.StringWidth(prefix)
	avail := max(width-prefixW, 1)

	var detailLine string
	switch {
	case detail == "" && snap.done:
		detailLine = prefix + st.paint(ansiOverlay, ansi.Truncate("done", avail, "…"))
	case detail == "":
		detailLine = prefix + st.paint(ansiOverlay, ansi.Truncate("waiting for native output…", avail, "…"))
	case stageTag != "":
		tagPart := stageTag + "  "
		tagW := ansi.StringWidth(tagPart)
		if tagW+4 <= avail {
			detailLine = prefix + tagPart + st.paint(ansiSubtext, ansi.Truncate(detail, avail-tagW, "…"))
		} else {
			detailLine = prefix + st.paint(ansiSubtext, ansi.Truncate(detail, avail, "…"))
		}
	default:
		detailLine = prefix + st.paint(ansiSubtext, ansi.Truncate(detail, avail, "…"))
	}

	return []string{
		ansi.Truncate(header, width, "…"),
		ansi.Truncate(detailLine, width, "…"),
	}
}
