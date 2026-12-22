package tui

import (
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// Catppuccin Mocha-inspired palette with a pink primary accent. Keeping the
// colors in one place makes the package browser easy to re-theme and keeps
// contrast predictable across its header, tabs, rows and review screen.
var (
	catBase      = lipgloss.Color("#1e1e2e")
	catMantle    = lipgloss.Color("#181825")
	catCrust     = lipgloss.Color("#11111b")
	catSurface0  = lipgloss.Color("#313244")
	catSurface1  = lipgloss.Color("#45475a")
	catOverlay0  = lipgloss.Color("#6c7086")
	catOverlay1  = lipgloss.Color("#7f849c")
	catSubtext0  = lipgloss.Color("#a6adc8")
	catSubtext1  = lipgloss.Color("#bac2de")
	catText      = lipgloss.Color("#cdd6f4")
	catRosewater = lipgloss.Color("#f5e0dc")
	catPink      = lipgloss.Color("#f5c2e7")
	catMauve     = lipgloss.Color("#cba6f7")
	catLavender  = lipgloss.Color("#b4befe")
	catTeal      = lipgloss.Color("#94e2d5")
	catGreen     = lipgloss.Color("#a6e3a1")
	catYellow    = lipgloss.Color("#f9e2af")
	catPeach     = lipgloss.Color("#fab387")
	catRed       = lipgloss.Color("#f38ba8")
	catBlue      = lipgloss.Color("#89b4fa")
)

func clipWidth(s string, width int, tail string) string {
	if width < 1 {
		width = 1
	}
	return ansi.Truncate(s, width, tail)
}

// spreadStyled aligns right at the right edge when both parts fit. If they do
// not fit, it returns the clipped left part so the primary content survives on
// narrow terminals.
func spreadStyled(left, right string, width int) string {
	if width < 1 {
		return ""
	}
	if right == "" {
		return clipWidth(left, width, "…")
	}
	lw, rw := ansi.StringWidth(left), ansi.StringWidth(right)
	if lw+rw+2 > width {
		return clipWidth(left, width, "…")
	}
	return left + strings.Repeat(" ", width-lw-rw) + right
}

// clipTail keeps the end of a single-line query visible so the search caret
// never scrolls off-screen on narrow terminals.
func clipTail(s string, width int) string {
	if width < 1 {
		return ""
	}
	if ansi.StringWidth(s) <= width {
		return s
	}
	runes := []rune(s)
	for i := 1; i < len(runes); i++ {
		tail := "…" + string(runes[i:])
		if ansi.StringWidth(tail) <= width {
			return tail
		}
	}
	return clipWidth("…", width, "…")
}
