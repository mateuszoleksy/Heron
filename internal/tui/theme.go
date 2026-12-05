package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
)

// Heron palette: heron-red brand on slate/feather-grey chrome, teal "water"
// for sparklines. Amber and salmon are reserved for health signals.
var (
	cBrand   = lipgloss.Color("#E5484D")
	cSlate   = lipgloss.AdaptiveColor{Light: "#AAB3BF", Dark: "#3F4854"}
	cFeather = lipgloss.AdaptiveColor{Light: "#4E5D70", Dark: "#9AA8BA"}
	cText    = lipgloss.AdaptiveColor{Light: "#1F2328", Dark: "#DCE1E8"}
	cMuted   = lipgloss.AdaptiveColor{Light: "#6E7781", Dark: "#6B7480"}
	cWater   = lipgloss.Color("#56B6A9")
	cOK      = lipgloss.Color("#3FB950")
	cWarn    = lipgloss.Color("#D29922")
	cBad     = lipgloss.Color("#FF7B72")
	cOnBrand = lipgloss.Color("#FFFFFF")

	sBrand   = lipgloss.NewStyle().Foreground(cBrand).Bold(true)
	sLabel   = lipgloss.NewStyle().Foreground(cFeather)
	sText    = lipgloss.NewStyle().Foreground(cText)
	sMuted   = lipgloss.NewStyle().Foreground(cMuted)
	sWater   = lipgloss.NewStyle().Foreground(cWater)
	sBorder  = lipgloss.NewStyle().Foreground(cSlate)
	sColHead = lipgloss.NewStyle().Foreground(cFeather).Bold(true)
	sWarn    = lipgloss.NewStyle().Foreground(cWarn).Bold(true)
	sBad     = lipgloss.NewStyle().Foreground(cBad).Bold(true)
	sOK      = lipgloss.NewStyle().Foreground(cOK).Bold(true)
	sPill    = lipgloss.NewStyle().Background(cBrand).Foreground(cOnBrand).Bold(true).Padding(0, 1)
	sKey     = lipgloss.NewStyle().Foreground(cBrand).Bold(true)
)

var logoLines = []string{
	"╻ ╻┏━╸┏━┓┏━┓┏┓╻",
	"┣━┫┣╸ ┣┳┛┃ ┃┃┗┫",
	"╹ ╹┗━╸╹┗╸┗━┛╹ ╹",
}

func levelStyle(l Level) lipgloss.Style {
	switch l {
	case LevelBad:
		return sBad
	case LevelWarn:
		return sWarn
	}
	return sText
}

func levelGlyph(l Level) (string, lipgloss.TerminalColor) {
	switch l {
	case LevelBad:
		return "✖", cBad
	case LevelWarn:
		return "▲", cWarn
	}
	return "·", cMuted
}

const sparkRunes = "▁▂▃▄▅▆▇█"

// sparkline renders the last width values, right-aligned, scaled to their max.
func sparkline(values []float64, width int) string {
	if width <= 0 {
		return ""
	}
	if len(values) > width {
		values = values[len(values)-width:]
	}
	max := 0.0
	for _, v := range values {
		if v > max {
			max = v
		}
	}
	runes := []rune(sparkRunes)
	var b strings.Builder
	b.WriteString(strings.Repeat(" ", width-len(values)))
	for _, v := range values {
		if v <= 0 || max == 0 {
			b.WriteRune(' ')
			continue
		}
		i := int(v / max * float64(len(runes)-1))
		b.WriteRune(runes[min(i, len(runes)-1)])
	}
	return b.String()
}

func humanBytes(b float64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%.0fB", b)
	}
	div, exp := float64(unit), 0
	for n := b / unit; n >= unit && exp < 4; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f%ci", b/div, "KMGTP"[exp])
}

func humanRate(b float64) string {
	if b < 0.5 {
		return "-"
	}
	return humanBytes(b) + "/s"
}

func humanAge(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

func humanDur(d time.Duration) string {
	switch {
	case d <= 0:
		return "-"
	case d < time.Millisecond:
		return fmt.Sprintf("%dµs", d.Microseconds())
	case d < 10*time.Millisecond:
		return fmt.Sprintf("%.1fms", float64(d)/float64(time.Millisecond))
	case d < time.Second:
		return fmt.Sprintf("%dms", d.Milliseconds())
	default:
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
}

func humanPct(p float64) string {
	if p < 0 {
		return "-"
	}
	if p == 0 {
		return "0%"
	}
	if p < 10 {
		return fmt.Sprintf("%.1f%%", p)
	}
	return fmt.Sprintf("%.0f%%", p)
}

func countOrDash(n uint32) string {
	if n == 0 {
		return "-"
	}
	return fmt.Sprint(n)
}
