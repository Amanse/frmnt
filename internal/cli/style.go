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
	ansiBold    = "1"
	ansiDim     = "2"
	ansiRed     = "1;38;5;203"
	ansiGreen   = "1;38;5;79"
	ansiAmber   = "1;38;5;179"
	ansiCyan    = "1;38;5;80"
	ansiBlue    = "38;5;75"
	ansiBarFill = "38;5;79"
	ansiBarRest = "2;38;5;240"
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
