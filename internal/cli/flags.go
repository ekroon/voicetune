package cli

import (
	"flag"
	"strings"
)

// parseInterleaved reorders CLI arguments so flags placed after subcommands or positional
// arguments (e.g. `voicetune draft "hello" --voice ./v --auto` or `voicetune rules list --json`)
// are parsed cleanly by Go's standard flag.FlagSet.
func parseInterleaved(fs *flag.FlagSet, args []string) error {
	return fs.Parse(reorderFlags(fs, args))
}

func reorderFlags(fs *flag.FlagSet, args []string) []string {
	flags := make([]string, 0, len(args))
	pos := make([]string, 0, len(args))

	for i := 0; i < len(args); i++ {
		tok := args[i]
		if tok == "--" {
			pos = append(pos, args[i:]...)
			break
		}
		if len(tok) <= 1 || tok[0] != '-' {
			pos = append(pos, tok)
			continue
		}

		trimmed := strings.TrimLeft(tok, "-")
		name, _, hasEq := strings.Cut(trimmed, "=")
		f := fs.Lookup(name)
		if f == nil {
			// Preserve unknown flags in the flag section so fs.Parse reports a clear error
			// instead of swallowing them as positional user text.
			flags = append(flags, tok)
			continue
		}

		isBool := false
		if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
			isBool = true
		}

		flags = append(flags, tok)
		if !isBool && !hasEq && i+1 < len(args) {
			i++
			flags = append(flags, args[i])
		}
	}

	return append(flags, pos...)
}

// extractGlobalFlags pulls leading `--voice` and `--model` flags placed before the subcommand
// (e.g. `voicetune --voice ./v doctor`) so they can be forwarded to the subcommand.
func extractGlobalFlags(args []string) (forwarded []string, rest []string) {
	i := 0
	for i < len(args) {
		tok := args[i]
		switch {
		case tok == "--voice" || tok == "-voice" || tok == "--model" || tok == "-model":
			if i+1 < len(args) {
				forwarded = append(forwarded, tok, args[i+1])
				i += 2
				continue
			}
		case strings.HasPrefix(tok, "--voice=") || strings.HasPrefix(tok, "-voice=") ||
			strings.HasPrefix(tok, "--model=") || strings.HasPrefix(tok, "-model="):
			forwarded = append(forwarded, tok)
			i++
			continue
		}
		break
	}
	return forwarded, args[i:]
}

var knownCommands = []string{
	"draft", "feedback", "rules", "score", "sync", "stats", "doctor", "upgrade", "update", "init", "mcp", "help", "version",
}

// closestCommand returns a known subcommand if token looks like a likely typo (edit distance <= 2).
func closestCommand(token string) string {
	low := strings.ToLower(strings.TrimSpace(token))
	if len(low) < 3 || strings.ContainsAny(low, " \t\n.,!?;:") {
		return ""
	}
	best := ""
	bestDist := 3
	for _, cmd := range knownCommands {
		maxDist := 1
		if len(cmd) >= 5 {
			maxDist = 2
		}
		d := editDistanceStrings(low, cmd)
		if d > 0 && d <= maxDist && d < bestDist {
			bestDist = d
			best = cmd
		}
	}
	return best
}

func editDistanceStrings(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	prev := make([]int, len(rb)+1)
	curr := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		curr[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			curr[j] = min(min(prev[j]+1, curr[j-1]+1), prev[j-1]+cost)
		}
		prev, curr = curr, prev
	}
	return prev[len(rb)]
}

func voiceFlagHint(voiceDir string) string {
	if strings.TrimSpace(voiceDir) == "" {
		return ""
	}
	return " --voice " + voiceDir
}
