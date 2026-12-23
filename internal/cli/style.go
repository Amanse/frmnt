package cli

import (
	"fmt"
	"io"
	"os"
	"strings"

	"frmnt/internal/model"
)

// styleSet applies lightweight ANSI styling only when the destination is an
// interactive terminal (or color is explicitly forced by the environment).
type styleSet struct {
	color bool
}

func newStyles(w io.Writer) styleSet {
	return styleSet{color: colorEnabled(w)}
}

func colorEnabled(w io.Writer) bool {
	if os.Getenv("NO_COLOR") != "" {
		return false
	}
	if strings.EqualFold(os.Getenv("TERM"), "dumb") {
		return false
	}
	for _, key := range []string{"CLICOLOR_FORCE", "FORCE_COLOR"} {
		if value := os.Getenv(key); value != "" && value != "0" {
			return true
		}
	}
	return isTTY(w)
}

const (
	ansiBold      = "1"
	ansiDim       = "2"
	ansiRed       = "1;38;5;203"
	ansiGreen     = "1;38;5;79"
	ansiAmber     = "1;38;5;179"
	ansiCyan      = "1;38;5;80"
	ansiBlue      = "38;5;75"
	ansiPink      = "38;2;245;194;231"   // Catppuccin Mocha Pink (#f5c2e7)
	ansiPinkBold  = "1;38;2;245;194;231" // Bold Mocha Pink
	ansiFlamingo  = "38;2;242;205;205"   // Catppuccin Mocha Flamingo (#f2cdcd)
	ansiRosewater = "1;38;2;245;224;220" // Bold Mocha Rosewater (#f5e0dc)
	ansiMauve     = "38;2;203;166;247"   // Catppuccin Mocha Mauve (#cba6f7)
	ansiSky       = "38;2;137;180;250"   // Catppuccin Mocha Blue (#89b4fa)
	ansiTeal      = "38;2;148;226;213"   // Catppuccin Mocha Teal (#94e2d5)
	ansiPeach     = "38;2;250;179;135"   // Catppuccin Mocha Peach (#fab387)
	ansiMint      = "1;38;2;166;227;161" // Bold Mocha Green (#a6e3a1)
	ansiCoral     = "38;2;243;139;168"   // Catppuccin Mocha Red (#f38ba8)
	ansiYellow    = "38;2;249;226;175"   // Catppuccin Mocha Yellow (#f9e2af)
	ansiSubtext   = "38;2;186;194;222"   // Catppuccin Mocha Subtext1 (#bac2de)
	ansiOverlay   = "38;2;127;132;156"   // Catppuccin Mocha Overlay1 (#7f849c)
	ansiFaint     = "38;2;108;112;134"   // Catppuccin Mocha Overlay0 (#6c7086)
)

func (s styleSet) paint(code, text string) string {
	if !s.color || text == "" {
		return text
	}
	return "\x1b[" + code + "m" + text + "\x1b[0m"
}

func (s styleSet) bold(text string) string    { return s.paint(ansiBold, text) }
func (s styleSet) dim(text string) string     { return s.paint(ansiDim, text) }
func (s styleSet) title(text string) string   { return s.paint(ansiCyan, text) }
func (s styleSet) success(text string) string { return s.paint(ansiGreen, text) }
func (s styleSet) warning(text string) string { return s.paint(ansiAmber, text) }
func (s styleSet) danger(text string) string  { return s.paint(ansiRed, text) }
func (s styleSet) accent(text string) string  { return s.paint(ansiBlue, text) }
func (s styleSet) kind(k model.Kind) string   { return s.paint(ansiBlue, string(k)) }

func (s styleSet) kindCatppuccin(k model.Kind) string {
	switch k {
	case model.Formula:
		return s.paint(ansiMauve, string(k))
	case model.Cask:
		return s.paint(ansiSky, string(k))
	case model.Tap:
		return s.paint(ansiPeach, string(k))
	default:
		return s.paint(ansiFlamingo, string(k))
	}
}

func (s styleSet) operationStatus(status string) string {
	switch status {
	case "complete":
		return s.success(status)
	case "failed", "error":
		return s.danger(status)
	default:
		return s.warning(status)
	}
}

func plural(n int, singular, pluralForm string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, singular)
	}
	return fmt.Sprintf("%d %s", n, pluralForm)
}

func capitalize(value string) string {
	if value == "" {
		return value
	}
	return strings.ToUpper(value[:1]) + value[1:]
}
