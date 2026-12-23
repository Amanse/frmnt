package tui

import (
	"image/color"
	"strings"
	"time"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"frmnt/internal/model"
	"github.com/charmbracelet/x/ansi"
)

// Catppuccin Mocha palette with a soft pastel pink primary accent.
var (
	// Surfaces (Catppuccin Mocha Base / Mantle / Surface0 / Surface1)
	colorCanvas      = lipgloss.Color("#1e1e2e") // Mocha Base (softer dark backdrop)
	colorPanelRaised = lipgloss.Color("#292a3d") // Elevated search well / bar surface
	colorPillBg      = lipgloss.Color("#313244") // Mocha Surface0 pill fill
	colorRowActive   = lipgloss.Color("#2d2a40") // Soft pink-tinted focused row surface
	colorBorder      = lipgloss.Color("#45475a") // Mocha Surface1 hairline frame
	colorBorderMuted = lipgloss.Color("#313244") // Mocha Surface0 secondary divider

	// Catppuccin pastel pink accent spectrum
	colorPink       = lipgloss.Color("#f5c2e7") // Mocha Pink (primary pastel accent)
	colorPinkSoft   = lipgloss.Color("#f2cdcd") // Mocha Flamingo (warm rose highlight)
	colorPinkBlush  = lipgloss.Color("#f5e0dc") // Mocha Rosewater (focused title)
	colorPinkBorder = lipgloss.Color("#d9a7ce") // Soft pastel pink focus border

	// Text hierarchy (Catppuccin Mocha Text / Subtext / Overlay)
	colorInk     = lipgloss.Color("#1e1e2e") // Mocha Base ink on pastel pink pills
	colorText    = lipgloss.Color("#cdd6f4") // Mocha Text
	colorSubtext = lipgloss.Color("#bac2de") // Mocha Subtext1
	colorMuted   = lipgloss.Color("#9399b2") // Mocha Overlay2
	colorFaint   = lipgloss.Color("#6c7086") // Mocha Overlay0

	// Semantic accents (Catppuccin Mocha)
	colorMint     = lipgloss.Color("#a6e3a1") // Mocha Green (staged install)
	colorTeal     = lipgloss.Color("#94e2d5") // Mocha Teal (installed)
	colorMintBg   = lipgloss.Color("#253632") // Soft green pill fill
	colorCoral    = lipgloss.Color("#f38ba8") // Mocha Red (staged remove / error)
	colorCoralBg  = lipgloss.Color("#3c2635") // Soft rose-red pill fill
	colorAmber    = lipgloss.Color("#f9e2af") // Mocha Yellow (warning / attention)
	colorAmberBg  = lipgloss.Color("#3a342a") // Soft yellow pill fill
	colorLavender = lipgloss.Color("#cba6f7") // Mocha Mauve (formula badge)
	colorSky      = lipgloss.Color("#89b4fa") // Mocha Blue (cask badge)
	colorRoseGold = lipgloss.Color("#fab387") // Mocha Peach (tap badge)
)

// Spinner animation frames for async native operations.
var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

const spinnerInterval = 80 * time.Millisecond

type spinnerTickMsg struct{}

func scheduleSpinnerTick() tea.Cmd {
	return tea.Tick(spinnerInterval, func(time.Time) tea.Msg {
		return spinnerTickMsg{}
	})
}

func spinnerGlyph(frame int) string {
	return spinnerFrames[frame%len(spinnerFrames)]
}

// sanitizeText accepts untrusted plain text, collapses whitespace onto a
// single terminal line, strips ANSI escape codes, control characters, and
// bidi formatting runes, and bounds total length to 512 runes.
func sanitizeText(s string) string {
	const maxRunes = 512
	var out strings.Builder
	count := 0
	space := false
	for _, r := range ansi.Strip(s) {
		if unicode.IsSpace(r) {
			space = count > 0
			continue
		}
		if unicode.IsControl(r) || (unicode.Is(unicode.Cf, r) && r != '\u200c' && r != '\u200d') {
			continue
		}
		if space && count < maxRunes {
			out.WriteByte(' ')
			count++
		}
		if count >= maxRunes {
			break
		}
		space = false
		out.WriteRune(r)
		count++
	}
	return strings.TrimSpace(out.String())
}

// clipWidth truncates s to at most width display cells using tail when clipped.
func clipWidth(s string, width int, tail string) string {
	if width < 1 {
		return ""
	}
	if ansi.StringWidth(s) <= width {
		return s
	}
	return ansi.Truncate(s, width, tail)
}

// clipTail keeps the trailing portion of a single-line query visible so the
// active text caret never scrolls past the right edge of narrow inputs.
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

// padRight pads or clips a single line to an exact visual cell width.
func padRight(s string, width int) string {
	if width < 1 {
		return ""
	}
	clipped := clipWidth(s, width, "…")
	w := ansi.StringWidth(clipped)
	if w < width {
		return clipped + strings.Repeat(" ", width-w)
	}
	return clipped
}

// fillRow renders a single line padded across width with a uniform background.
func fillRow(s string, width int, bg color.Color) string {
	if width < 1 {
		return ""
	}
	clipped := clipWidth(s, width, "…")
	w := ansi.StringWidth(clipped)
	pad := ""
	if w < width {
		pad = lipgloss.NewStyle().Background(bg).Render(strings.Repeat(" ", width-w))
	}
	return clipped + pad
}

// spreadStyled places left on the left edge and right on the right edge when
// both fit with at least gap spaces between them; otherwise clips left cleanly.
func spreadStyled(left, right string, width int) string {
	return spreadStyledGap(left, right, width, 2)
}

func spreadStyledGap(left, right string, width, gap int) string {
	if width < 1 {
		return ""
	}
	if right == "" {
		return clipWidth(left, width, "…")
	}
	lw, rw := ansi.StringWidth(left), ansi.StringWidth(right)
	if lw+rw+gap > width {
		return clipWidth(left, width, "…")
	}
	return left + strings.Repeat(" ", width-lw-rw) + right
}

// spreadRowBg aligns left and right across an exact-width row filled with bg
// (or plain spaces when bg is nil), clipping left before dropping right so
// status and protection badges stay visible and scrollbars stay flush-right.
func spreadRowBg(left, right string, width int, bg color.Color) string {
	if width < 1 {
		return ""
	}
	fill := func(s string) string {
		if bg != nil {
			return fillRow(s, width, bg)
		}
		return padRight(s, width)
	}
	bgSpace := func(n int) string {
		if n <= 0 {
			return ""
		}
		sp := strings.Repeat(" ", n)
		if bg != nil {
			return lipgloss.NewStyle().Background(bg).Render(sp)
		}
		return sp
	}
	if right == "" {
		return fill(left)
	}
	lw, rw := ansi.StringWidth(left), ansi.StringWidth(right)
	if lw+rw+2 > width {
		avail := width - rw - 2
		if avail >= 6 {
			cl := clipWidth(left, avail, "…")
			clw := ansi.StringWidth(cl)
			return cl + bgSpace(width-clw-rw) + right
		}
		return fill(left)
	}
	return left + bgSpace(width-lw-rw) + right
}

// wrapWords splits plain text into at most maxLines lines, each <= width cells.
func wrapWords(text string, width, maxLines int) []string {
	text = strings.TrimSpace(text)
	if text == "" || width < 1 || maxLines < 1 {
		return nil
	}
	words := strings.Fields(text)
	if len(words) == 0 {
		return nil
	}
	var lines []string
	cur := ""
	for idx, word := range words {
		if cur == "" {
			if ansi.StringWidth(word) > width {
				cur = clipWidth(word, width, "…")
			} else {
				cur = word
			}
		} else if ansi.StringWidth(cur)+1+ansi.StringWidth(word) <= width {
			cur += " " + word
		} else {
			if len(lines)+1 >= maxLines {
				rest := cur + " " + strings.Join(words[idx:], " ")
				lines = append(lines, clipWidth(rest, width, "…"))
				return lines
			}
			lines = append(lines, cur)
			if ansi.StringWidth(word) > width {
				cur = clipWidth(word, width, "…")
			} else {
				cur = word
			}
		}
	}
	if cur != "" {
		lines = append(lines, clipWidth(cur, width, "…"))
	}
	return lines
}

// renderPill draws a compact tinted badge with horizontal padding.
func renderPill(label string, fg, bg color.Color, bold bool) string {
	st := lipgloss.NewStyle().Foreground(fg).Background(bg).Padding(0, 1)
	if bold {
		st = st.Bold(true)
	}
	return st.Render(label)
}

// renderKeyHint renders a tactile keycap shortcut pair (e.g. "Space stage").
func renderKeyHint(key, label string) string {
	k := lipgloss.NewStyle().Bold(true).Foreground(colorPinkSoft).Render(key)
	l := lipgloss.NewStyle().Foreground(colorMuted).Render(label)
	return k + " " + l
}

// renderBrandMark renders the signature pink frmnt geometric diamond & wordmark.
func renderBrandMark(focused bool) string {
	if !focused {
		return lipgloss.NewStyle().Bold(true).Foreground(colorMuted).Render("◈ frmnt")
	}
	mark := lipgloss.NewStyle().Bold(true).Foreground(colorPink).Render("◈")
	word := lipgloss.NewStyle().Bold(true).Foreground(colorPinkBlush).Render("frmnt")
	return mark + " " + word
}

// kindBadge returns a crisp fixed-width kind pill (3 chars) in its accent hue.
func kindBadge(kind model.Kind, bg color.Color) string {
	label, fg := kindMeta(kind)
	st := lipgloss.NewStyle().Foreground(fg)
	if bg != nil {
		st = st.Background(bg)
	}
	return st.Render(label)
}

func kindMeta(kind model.Kind) (short string, fg color.Color) {
	switch kind {
	case model.Formula:
		return "fml", colorLavender
	case model.Cask:
		return "csk", colorSky
	case model.Tap:
		return "tap", colorRoseGold
	case "github":
		return "gh ", colorPinkSoft
	default:
		s := sanitizeText(string(kind))
		return padRight(clipWidth(s, 3, ""), 3), colorMuted
	}
}

func kindFullLabel(kind model.Kind) string {
	switch kind {
	case "":
		return "All"
	case model.Formula:
		return "Formula"
	case model.Cask:
		return "Cask"
	case model.Tap:
		return "Tap"
	case "github":
		return "GitHub"
	default:
		return sanitizeText(string(kind))
	}
}

// panelSpec defines a rounded exact-width box drawn by renderPanel.
type panelSpec struct {
	title       string
	rightTitle  string
	body        []string
	width       int
	height      int
	borderColor color.Color
	titleColor  color.Color
	bg          color.Color
	padX        int
}

// renderPanel builds an exact-dimension rounded card (`╭─╮│╰─╯`) where every
// output line has visual width == spec.width and len(lines) == spec.height.
// Exact geometry guarantees deterministic mouse hitboxes and zero terminal wrap.
func renderPanel(spec panelSpec) []string {
	w := max(spec.width, 4)
	h := max(spec.height, 3)
	bc := spec.borderColor
	if bc == nil {
		bc = colorBorder
	}
	tc := spec.titleColor
	if tc == nil {
		tc = colorPinkSoft
	}
	bStyle := lipgloss.NewStyle().Foreground(bc)
	tStyle := lipgloss.NewStyle().Bold(true).Foreground(tc)

	innerW := w - 2
	// Top border: ╭─ Title ────── Right ─╮
	var top string
	if (spec.title == "" && spec.rightTitle == "") || innerW < 4 {
		top = bStyle.Render("╭" + strings.Repeat("─", innerW) + "╮")
	} else {
		leftSeg := ""
		if spec.title != "" {
			leftSeg = bStyle.Render("─ ") + tStyle.Render(spec.title) + bStyle.Render(" ")
		}
		rightSeg := ""
		if spec.rightTitle != "" {
			rightSeg = bStyle.Render(" ") + spec.rightTitle + bStyle.Render(" ─")
		}
		lw, rw := ansi.StringWidth(leftSeg), ansi.StringWidth(rightSeg)
		switch {
		case lw+rw+1 <= innerW:
			fill := strings.Repeat("─", innerW-lw-rw)
			top = bStyle.Render("╭") + leftSeg + bStyle.Render(fill) + rightSeg + bStyle.Render("╮")
		case lw <= innerW:
			fill := strings.Repeat("─", innerW-lw)
			top = bStyle.Render("╭") + leftSeg + bStyle.Render(fill) + bStyle.Render("╮")
		default:
			cl := clipWidth(spec.title, max(innerW-3, 1), "…")
			seg := bStyle.Render("─ ") + tStyle.Render(cl) + bStyle.Render(" ")
			rem := max(innerW-ansi.StringWidth(seg), 0)
			top = bStyle.Render("╭") + seg + bStyle.Render(strings.Repeat("─", rem)) + bStyle.Render("╮")
		}
	}

	bodyH := h - 2
	pad := min(max(spec.padX, 0), max((innerW-1)/2, 0))
	contentW := max(innerW-2*pad, 1)
	leftPad := strings.Repeat(" ", pad)
	rightPad := strings.Repeat(" ", pad)
	if spec.bg != nil {
		bgSt := lipgloss.NewStyle().Background(spec.bg)
		leftPad = bgSt.Render(leftPad)
		rightPad = bgSt.Render(rightPad)
	}
	vert := bStyle.Render("│")

	lines := make([]string, 0, h)
	lines = append(lines, top)
	for i := 0; i < bodyH; i++ {
		raw := ""
		if i < len(spec.body) {
			raw = spec.body[i]
		}
		var mid string
		if spec.bg != nil {
			mid = fillRow(raw, contentW, spec.bg)
		} else {
			mid = padRight(raw, contentW)
		}
		line := vert + leftPad + mid + rightPad + vert
		lines = append(lines, clipWidth(line, w, "…"))
	}
	lines = append(lines, bStyle.Render("╰"+strings.Repeat("─", innerW)+"╯"))
	return lines
}

// renderScrollbar returns height single-cell track/thumb strings for a vertical
// list scrollbar. When all items fit, every cell is an empty space so no rail
// clutters short lists.
func renderScrollbar(total, visible, offset, height int) []string {
	out := make([]string, height)
	if height <= 0 {
		return out
	}
	if total <= visible || total <= 0 || visible <= 0 {
		for i := range out {
			out[i] = " "
		}
		return out
	}
	thumbH := max((visible*height)/total, 1)
	if thumbH > height {
		thumbH = height
	}
	maxOff := max(total-visible, 1)
	clampedOff := min(max(offset, 0), maxOff)
	thumbStart := 0
	if height > thumbH {
		thumbStart = (clampedOff * (height - thumbH)) / maxOff
	}
	thumb := lipgloss.NewStyle().Foreground(colorPink).Render("┃")
	track := lipgloss.NewStyle().Foreground(colorBorder).Render("│")
	for i := 0; i < height; i++ {
		if i >= thumbStart && i < thumbStart+thumbH {
			out[i] = thumb
		} else {
			out[i] = track
		}
	}
	return out
}

// joinColumns stitches left and right line slices side by side with a fixed
// spacer string, guaranteeing equal height and exact visual width.
func joinColumns(left []string, leftW int, spacer string, right []string, rightW int) []string {
	rows := max(len(left), len(right))
	out := make([]string, rows)
	for i := 0; i < rows; i++ {
		l, r := "", ""
		if i < len(left) {
			l = left[i]
		}
		if i < len(right) {
			r = right[i]
		}
		out[i] = padRight(l, leftW) + spacer + padRight(r, rightW)
	}
	return out
}

// scrollWindow computes a stable top offset keeping cursor visible inside a
// viewport of visible rows without jumping unnecessarily.
func scrollWindow(cursor, scroll, total, visible int) int {
	if total <= 0 || visible <= 0 {
		return 0
	}
	start := scroll
	if cursor < start {
		start = cursor
	}
	if cursor >= start+visible {
		start = cursor - visible + 1
	}
	if maxStart := max(total-visible, 0); start > maxStart {
		start = maxStart
	}
	if start < 0 {
		start = 0
	}
	return start
}

// fuzzy returns true when every rune of query appears in order in value using
// per-rune case folding so matching is 1:1 with highlightFuzzy.
func fuzzy(query, value string) bool {
	var q []rune
	for _, r := range query {
		q = append(q, unicode.ToLower(r))
	}
	if len(q) == 0 {
		return true
	}
	i := 0
	for _, r := range value {
		if unicode.ToLower(r) == q[i] {
			i++
			if i == len(q) {
				return true
			}
		}
	}
	return false
}

// highlightFuzzy styles text with baseStyle and emphasizes the first
// case-insensitive subsequence matching query using matchStyle. Uses per-rune
// unicode.ToLower so indices stay 1:1 with text even for case-expanding runes.
func highlightFuzzy(query, text string, baseStyle, matchStyle lipgloss.Style) string {
	var q []rune
	for _, r := range strings.TrimSpace(query) {
		q = append(q, unicode.ToLower(r))
	}
	if len(q) == 0 || text == "" {
		return baseStyle.Render(text)
	}
	runes := []rune(text)
	matched := make([]bool, len(runes))
	qi := 0
	for i, r := range runes {
		if qi < len(q) && unicode.ToLower(r) == q[qi] {
			matched[i] = true
			qi++
		}
	}
	if qi < len(q) {
		// Query matched elsewhere (e.g. kind or version); render text cleanly.
		return baseStyle.Render(text)
	}
	var b strings.Builder
	start := 0
	for start < len(runes) {
		isMatch := matched[start]
		end := start + 1
		for end < len(runes) && matched[end] == isMatch {
			end++
		}
		chunk := string(runes[start:end])
		if isMatch {
			b.WriteString(matchStyle.Render(chunk))
		} else {
			b.WriteString(baseStyle.Render(chunk))
		}
		start = end
	}
	return b.String()
}

// centerLines horizontally and vertically centers a rendered card within a
// viewport of width x height, returning the centered lines plus the card's
// top-left (offsetX, offsetY) origin for accurate cursor/mouse mapping.
func centerLines(card []string, cardW, viewW, viewH int) (lines []string, offsetX, offsetY int) {
	offsetX = max((viewW-cardW)/2, 0)
	offsetY = max((viewH-len(card))/2, 0)
	padX := strings.Repeat(" ", offsetX)
	lines = make([]string, 0, viewH)
	for i := 0; i < offsetY; i++ {
		lines = append(lines, "")
	}
	for _, line := range card {
		lines = append(lines, clipWidth(padX+line, viewW, "…"))
	}
	return lines, offsetX, offsetY
}
