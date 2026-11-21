package cli

import (
	"fmt"
	"io"
	"os"
	"strings"
)

type styler struct {
	color bool
}

func newStyler(w io.Writer, plain bool) styler {
	if plain || os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return styler{color: false}
	}
	f, ok := w.(*os.File)
	if !ok {
		return styler{color: false}
	}
	info, err := f.Stat()
	if err != nil {
		return styler{color: false}
	}
	return styler{color: (info.Mode() & os.ModeCharDevice) != 0}
}

func (s styler) wrap(code, text string) string {
	if !s.color {
		return text
	}
	return "\x1b[" + code + "m" + text + "\x1b[0m"
}

func (s styler) bold(t string) string   { return s.wrap("1", t) }
func (s styler) dim(t string) string    { return s.wrap("2", t) }
func (s styler) cyan(t string) string   { return s.wrap("36", t) }
func (s styler) green(t string) string  { return s.wrap("32", t) }
func (s styler) yellow(t string) string { return s.wrap("33", t) }
func (s styler) red(t string) string    { return s.wrap("31", t) }

func (s styler) scoreBadge(score int, tags []string) string {
	label := fmt.Sprintf("%d%%", score)
	if len(tags) > 0 {
		label += " · " + strings.Join(tags, ", ")
	}
	switch {
	case score >= 85:
		return s.green("(" + label + ")")
	case score >= 70:
		return s.yellow("(" + label + ")")
	default:
		return s.red("(" + label + ")")
	}
}

func (s styler) renderDiff(diff string) string {
	if !s.color {
		return diff
	}
	var b strings.Builder
	for _, line := range strings.Split(diff, "\n") {
		switch {
		case strings.HasPrefix(line, "+++") || strings.HasPrefix(line, "---"):
			b.WriteString(s.bold(line))
		case strings.HasPrefix(line, "@@"):
			b.WriteString(s.cyan(line))
		case strings.HasPrefix(line, "+"):
			b.WriteString(s.green(line))
		case strings.HasPrefix(line, "-"):
			b.WriteString(s.red(line))
		default:
			b.WriteString(line)
		}
		b.WriteByte('\n')
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func indentLines(text, prefix string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	for i, l := range lines {
		lines[i] = prefix + l
	}
	return strings.Join(lines, "\n")
}

func isTTYReader(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return (info.Mode() & os.ModeCharDevice) != 0
}
