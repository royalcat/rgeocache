package progress

import (
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"golang.org/x/term"
)

func (t *Tracker) terminalSize() (width, height int) {
	width, height = t.width, t.height
	if f, ok := t.writer.(*os.File); ok {
		if w, h, err := term.GetSize(int(f.Fd())); err == nil {
			if width == 0 {
				width = w
			}
			if height == 0 {
				height = h
			}
		}
	}
	if width <= 0 {
		width = 100
	}
	return width, height
}

func (t *Tracker) frameLocked(width, height int, final bool) []string {
	now := t.now()
	root := t.title
	if final || t.closed {
		root += "  done in " + formatDuration(now.Sub(t.started))
	} else {
		root += "  elapsed " + formatDuration(now.Sub(t.started))
	}
	lines := []string{root}

	var walk func(*Stage)
	walk = func(s *Stage) {
		for _, c := range s.children {
			lines = append(lines, c.line(width, now))
			walk(c)
		}
	}
	walk(t.root)

	if height > 0 && len(lines) > height-1 {
		maxLines := max(height-1, 1)
		if maxLines == 1 {
			lines = lines[:1]
		} else {
			lines = append(lines[:1], lines[len(lines)-(maxLines-1):]...)
		}
	}
	for i, line := range lines {
		lines[i] = truncateLine(line, width)
	}
	return lines
}

func (s *Stage) line(width int, now time.Time) string {
	indent := strings.Repeat("  ", max(s.depth, 0))
	if s.kind == kindGroup {
		line := indent + s.name
		switch {
		case s.failed != nil:
			line += "  failed"
		case s.done.Load():
			line += "  done in " + formatDuration(s.finished.Sub(s.started))
		}
		return line
	}
	return s.counterLine(width, now)
}

func (s *Stage) counterLine(width int, now time.Time) string {
	indent := strings.Repeat("  ", max(s.depth, 0))
	name := s.name
	cur := s.current.Load()
	total := s.total.Load()
	done := s.done.Load()
	elapsed := now.Sub(s.started)
	if done {
		elapsed = s.finished.Sub(s.started)
	}

	pct := ""
	if total > 0 {
		p := 100 * float64(cur) / float64(total)
		if p > 100 {
			p = 100
		}
		if done {
			p = 100
		}
		pct = fmt.Sprintf("%.1f%%", p)
	}

	frac := 0.0
	if total > 0 {
		frac = float64(cur) / float64(total)
		if done || frac > 1 {
			frac = 1
		}
	}

	counts := formatUnit(cur, s.unit)
	if total > 0 {
		counts += " / " + formatUnit(total, s.unit)
	}

	rate := ""
	if !done {
		if r := ratePerSecond(cur, elapsed); r > 0 {
			rate = formatUnit(r, s.unit) + "/s"
		}
	}
	elapsedText := ""
	if done {
		elapsedText = formatDuration(elapsed)
	}
	eta := ""
	if !done && total > 0 {
		if e, ok := etaSeconds(cur, total, elapsed); ok {
			eta = "ETA " + formatDuration(e)
		}
	}

	// A stage can finish without consuming its whole budget (the OSM index is
	// reused, for example). Show it as done instead of claiming 100% of bytes
	// that were never read.
	if done && (total == 0 || cur < total) {
		base := indent + name + "  [done]"
		segments := make([]string, 0, 2)
		if counts != "" {
			segments = append(segments, counts)
		}
		if elapsedText != "" {
			segments = append(segments, elapsedText)
		}
		for n := len(segments); n >= 0; n-- {
			line := base
			for _, seg := range segments[:n] {
				line += "  " + seg
			}
			if len(line) <= width {
				return line
			}
		}
		maxName := max(width-len(indent)-len("  [done]"), 4)
		line := indent + truncateName(name, maxName) + "  [done]"
		return truncateLine(line, width)
	}

	// Prefer the most informative combination that fits. The name is what
	// gives way first, then the rate, then the counts.
	type layout struct {
		counts, rate, eta bool
	}
	layouts := []layout{
		{true, true, true},
		{true, false, true},
		{true, true, false},
		{true, false, false},
		{false, false, true},
		{false, false, false},
	}
	for _, l := range layouts {
		for _, barWidth := range []int{20, 16, 12, 8, 4} {
			line, ok := buildCounterLine(indent, name, barWidth, width, pct, frac, total == 0, counts, rate, elapsedText, eta, l.counts, l.rate, l.eta, now)
			if ok {
				return line
			}
		}
	}

	// Extremely narrow terminal: keep the name and percent only, but never
	// drop the bar entirely.
	barWidth := 4
	overhead := len(indent) + 2 + barWidth + 2 + 1 + len(pct)
	maxName := width - overhead
	if maxName < 4 {
		barWidth = max(width-len(indent)-len(pct)-7, 1)
		maxName = 4
	}
	name = truncateName(name, maxName)
	line := indent + name + "  [" + barString(frac, barWidth, total == 0, now) + "]"
	if pct != "" {
		line += " " + pct
	}
	return truncateLine(line, width)
}

func buildCounterLine(
	indent, name string, barWidth, width int, pct string, frac float64, indeterminate bool,
	counts, rate, elapsedText, eta string, wantCounts, wantRate, wantETA bool,
	now time.Time,
) (string, bool) {
	var parts []string
	if wantCounts && counts != "" {
		parts = append(parts, counts)
	}
	if wantRate && rate != "" {
		parts = append(parts, rate)
	}
	if wantETA && eta != "" {
		parts = append(parts, eta)
	}
	if elapsedText != "" {
		parts = append(parts, elapsedText)
	}

	bar := "[" + barString(frac, barWidth, indeterminate, now) + "]"
	line := indent + name + "  " + bar
	if pct != "" {
		line += " " + pct
	}
	for _, p := range parts {
		line += "  " + p
	}
	return line, len(line) <= width
}

func barString(frac float64, width int, indeterminate bool, now time.Time) string {
	if width < 1 {
		width = 1
	}
	if indeterminate {
		marker := int(now.UnixMilli()/200) % width
		out := make([]byte, width)
		for i := range out {
			out[i] = '-'
		}
		out[marker] = '>'
		return string(out)
	}
	if frac < 0 {
		frac = 0
	}
	if frac > 1 {
		frac = 1
	}
	filled := int(frac * float64(width))
	switch {
	case filled >= width:
		return strings.Repeat("=", width)
	case filled <= 0:
		return ">" + strings.Repeat("-", width-1)
	default:
		return strings.Repeat("=", filled-1) + ">" + strings.Repeat("-", width-filled)
	}
}

func truncateName(name string, maxLen int) string {
	if maxLen <= 0 {
		return ""
	}
	if len(name) <= maxLen {
		return name
	}
	if maxLen <= 3 {
		return name[:maxLen]
	}
	return name[:maxLen-3] + "..."
}

func truncateLine(line string, width int) string {
	if width <= 0 || len(line) <= width {
		return line
	}
	if width <= 3 {
		return line[:width]
	}
	return line[:width-3] + "..."
}

func (t *Tracker) drawLocked(final bool) {
	width, height := t.terminalSize()
	lines := t.frameLocked(width, height, final)
	if len(lines) == 0 {
		return
	}

	var b strings.Builder
	if t.prevLines > 0 {
		fmt.Fprintf(&b, "\x1b[%dA", t.prevLines)
	}
	for _, line := range lines {
		b.WriteString("\r\x1b[2K")
		b.WriteString(line)
		b.WriteByte('\n')
	}
	if extra := t.prevLines - len(lines); extra > 0 {
		for i := 0; i < extra; i++ {
			b.WriteString("\r\x1b[2K\n")
		}
		fmt.Fprintf(&b, "\x1b[%dA", extra)
	}
	b.WriteByte('\r')
	t.prevLines = len(lines)
	_, _ = io.WriteString(t.writer, b.String())
}

// clearFrameLocked erases the live frame and leaves the cursor where its first
// line was, so a log record can be written without corrupting the dashboard.
func (t *Tracker) clearFrameLocked() {
	if t.prevLines == 0 {
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\x1b[%dA", t.prevLines)
	for i := 0; i < t.prevLines; i++ {
		b.WriteString("\r\x1b[2K")
		if i < t.prevLines-1 {
			b.WriteByte('\n')
		}
	}
	if t.prevLines > 1 {
		fmt.Fprintf(&b, "\x1b[%dA", t.prevLines-1)
	}
	b.WriteByte('\r')
	t.prevLines = 0
	_, _ = io.WriteString(t.writer, b.String())
}
