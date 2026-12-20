package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"

	"frmnt/internal/model"
	"frmnt/internal/progress"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/term"
)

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

type progressDisplay struct {
	mu       sync.Mutex
	out      io.Writer
	styles   styleSet
	action   string
	id       model.ID
	index    int
	total    int
	line     string
	active   bool
	done     bool
	frame    int
	rendered int
	hidden   bool
	stopOnce sync.Once
	stopCh   chan struct{}
	doneCh   chan struct{}
}

func newProgressDisplay(out io.Writer) *progressDisplay {
	d := &progressDisplay{out: out, styles: newStyles(out), stopCh: make(chan struct{}), doneCh: make(chan struct{})}
	go d.tick()
	return d
}

func (d *progressDisplay) tick() {
	defer close(d.doneCh)
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-d.stopCh:
			return
		case <-ticker.C:
			d.mu.Lock()
			if d.active && !d.done {
				d.frame++
				d.renderLocked()
			}
			d.mu.Unlock()
		}
	}
}

func (d *progressDisplay) event(ev progress.Event) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if ev.Line != "" {
		d.line = cleanProgressLine(ev.Line)
		d.active = true
		d.renderLocked()
		return
	}
	if ev.Action != "" {
		d.action = ev.Action
		d.id = ev.ID
		d.index = ev.Index
		d.total = ev.Total
		d.line = ""
		d.active = true
		d.done = ev.Done
		if !ev.Done {
			d.frame = 0
		}
		d.renderLocked()
		return
	}
	if ev.Done {
		d.done = true
		d.renderLocked()
	}
}

func (d *progressDisplay) stop() {
	d.stopOnce.Do(func() { close(d.stopCh) })
	<-d.doneCh
	d.mu.Lock()
	defer d.mu.Unlock()
	d.clearLocked()
}

func (d *progressDisplay) renderLocked() {
	if !d.active {
		return
	}
	lines := progressFrame(d.action, d.id, d.index, d.total, d.frame, d.done, d.line, terminalWidth(d.out), d.styles)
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

func cleanProgressLine(line string) string {
	line = ansi.Strip(line)
	line = strings.Map(func(r rune) rune {
		switch {
		case r == '\t':
			return ' '
		case r == '\n' || r == '\r':
			return ' '
		case unicode.IsControl(r):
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

func pulseValue(frame int) float64 {
	const period = 36
	x := frame % period
	if x < 0 {
		x = -x
	}
	if x > period/2 {
		x = period - x
	}
	return float64(x) / float64(period/2)
}

// progressFrame builds the transient progress panel. It never returns lines
// wider than width, and includes the latest native output line beneath the bar.
func progressFrame(action string, id model.ID, index, total, frame int, done bool, line string, width int, st styleSet) []string {
	if width < 1 {
		width = 1
	}
	if action == "" {
		action = "Working"
	}
	header := ""
	if total > 0 {
		header += st.accent(fmt.Sprintf("[%d/%d] ", index, total))
	}
	header += st.bold(action)
	if id.Name != "" {
		header += " " + st.kind(id.Kind) + " " + st.title(id.Name)
	}
	header = ansi.Truncate(header, width, "…")

	barWidth := 24
	if width < 56 {
		barWidth = max(width-14, 1)
	}
	fraction := 0.0
	switch {
	case done:
		if total > 0 && index < total {
			if index < 0 {
				index = 0
			}
			fraction = float64(index) / float64(total)
		} else {
			fraction = 1
		}
	case total > 0:
		base := float64(index - 1)
		if base < 0 {
			base = 0
		}
		fraction = (base + 0.25 + 0.60*pulseValue(frame)) / float64(total)
	default:
		fraction = 0.15 + 0.70*pulseValue(frame)
	}
	if fraction < 0 {
		fraction = 0
	}
	if fraction > 1 {
		fraction = 1
	}
	filled := int(fraction*float64(barWidth) + 0.5)
	if filled > barWidth {
		filled = barWidth
	}
	bar := st.paint(ansiBarFill, strings.Repeat("█", filled)) +
		st.paint(ansiBarRest, strings.Repeat("░", barWidth-filled))
	barLine := bar + " " + st.dim(fmt.Sprintf("%3d%%", int(fraction*100+0.5)))
	barLine = ansi.Truncate(barLine, width, "…")

	detail := cleanProgressLine(line)
	if detail == "" {
		detail = "waiting for native output…"
	}
	var detailLine string
	if width > 4 {
		detail = ansi.Truncate(detail, width-4, "…")
		detailLine = "  " + st.dim("↳ ") + detail
	} else {
		detailLine = ansi.Truncate(detail, width, "…")
	}
	return []string{header, barLine, detailLine}
}
