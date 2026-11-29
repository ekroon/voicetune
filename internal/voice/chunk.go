package voice

import (
	"regexp"
	"strings"
)

// UnitMode selects whether text is stepped through paragraph-by-paragraph or line-by-line.
type UnitMode string

const (
	UnitParagraph UnitMode = "paragraph"
	UnitLine      UnitMode = "line"
)

// Unit is one editable chunk of the user's draft or outline.
type Unit struct {
	Index          int    `json:"index"`
	ParagraphIndex int    `json:"paragraph_index"`
	Original       string `json:"original"`
	IsFixed        bool   `json:"is_fixed,omitempty"`   // true for fenced code blocks and headings kept verbatim
	FixedKind      string `json:"fixed_kind,omitempty"` // "code" or "heading"
}

// SplitUnits breaks raw input text into paragraphs or lines/sentences while keeping
// fenced code blocks and standalone Markdown headings intact and tracking original paragraph boundaries.
func SplitUnits(text string, mode UnitMode) []Unit {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}

	blocks := splitPreservingFixedBlocks(text)
	var units []Unit
	idx := 0
	paraIdx := 0

	for _, b := range blocks {
		if b.fixedKind != "" {
			units = append(units, Unit{
				Index:          idx,
				ParagraphIndex: paraIdx,
				Original:       b.text,
				IsFixed:        true,
				FixedKind:      b.fixedKind,
			})
			idx++
			paraIdx++
			continue
		}
		for _, para := range splitParagraphs(b.text) {
			if mode == UnitLine {
				for _, line := range splitIntoLinesOrSentences(para) {
					units = append(units, Unit{Index: idx, ParagraphIndex: paraIdx, Original: line})
					idx++
				}
			} else {
				units = append(units, Unit{Index: idx, ParagraphIndex: paraIdx, Original: para})
				idx++
			}
			paraIdx++
		}
	}
	return units
}

// ConvertUnits re-chunks a slice of remaining units into the target mode while preserving
// code blocks and original paragraph boundaries (so line -> paragraph re-merges sentences
// that belonged to the same paragraph).
func ConvertUnits(remaining []Unit, target UnitMode) []Unit {
	if len(remaining) == 0 {
		return nil
	}
	var out []Unit
	if target == UnitLine {
		for _, u := range remaining {
			if u.IsFixed {
				out = append(out, u)
				continue
			}
			for _, line := range splitIntoLinesOrSentences(u.Original) {
				out = append(out, Unit{ParagraphIndex: u.ParagraphIndex, Original: line})
			}
		}
	} else {
		for i := 0; i < len(remaining); {
			u := remaining[i]
			if u.IsFixed {
				out = append(out, u)
				i++
				continue
			}
			group := []string{strings.TrimSpace(u.Original)}
			pIdx := u.ParagraphIndex
			j := i + 1
			for j < len(remaining) && !remaining[j].IsFixed && remaining[j].ParagraphIndex == pIdx {
				group = append(group, strings.TrimSpace(remaining[j].Original))
				j++
			}
			out = append(out, Unit{
				ParagraphIndex: pIdx,
				Original:       strings.Join(group, " "),
			})
			i = j
		}
	}
	for i := range out {
		out[i].Index = i
	}
	return out
}

// JoinUnits reassembles accepted units into a coherent document.
func JoinUnits(texts []string, mode UnitMode) string {
	var nonEmpty []string
	for _, t := range texts {
		t = strings.TrimSpace(t)
		if t != "" {
			nonEmpty = append(nonEmpty, t)
		}
	}
	if mode == UnitLine {
		return strings.Join(nonEmpty, "\n")
	}
	return strings.Join(nonEmpty, "\n\n")
}

// JoinByParagraph reassembles accepted units respecting their original ParagraphIndex.
// Units from the same paragraph join with a single space (or newline in pure line mode when
// lines were distinct source lines); distinct paragraphs separate with a blank line.
func JoinByParagraph(units []Unit, accepted []string, hasAccepted []bool, mode UnitMode) string {
	type entry struct {
		paraIdx int
		isFixed bool
		text    string
	}
	var entries []entry
	for i, u := range units {
		if i >= len(accepted) {
			break
		}
		if hasAccepted != nil && !hasAccepted[i] {
			continue
		}
		t := strings.TrimSpace(accepted[i])
		if t == "" {
			continue
		}
		entries = append(entries, entry{paraIdx: u.ParagraphIndex, isFixed: u.IsFixed, text: t})
	}
	if len(entries) == 0 {
		return ""
	}
	if mode == UnitLine {
		// Check if multiple paragraphs exist; preserve blank lines between paragraphs and newlines within.
		var parts []string
		for i, e := range entries {
			if i > 0 {
				if e.paraIdx != entries[i-1].paraIdx || e.isFixed || entries[i-1].isFixed {
					parts = append(parts, "\n\n")
				} else {
					parts = append(parts, "\n")
				}
			}
			parts = append(parts, e.text)
		}
		return strings.Join(parts, "")
	}
	var parts []string
	for i, e := range entries {
		if i > 0 {
			if e.paraIdx == entries[i-1].paraIdx && !e.isFixed && !entries[i-1].isFixed {
				parts = append(parts, " ")
			} else {
				parts = append(parts, "\n\n")
			}
		}
		parts = append(parts, e.text)
	}
	return strings.Join(parts, "")
}

// DetectDocType infers a reasonable document type from the input text when not explicitly set.
func DetectDocType(text string) string {
	lower := strings.ToLower(text)
	if adrMarkerRe.MatchString(lower) {
		return "adr"
	}
	switch {
	case strings.Contains(lower, "slack") || strings.Contains(lower, "tl;dr") || strings.Contains(lower, "hey team") || strings.Contains(lower, "channel"):
		return "slack"
	case strings.Contains(lower, "issue") || strings.Contains(lower, "bug") || strings.Contains(lower, "repro") || strings.Contains(lower, "definition of done"):
		return "github-issue"
	case strings.Contains(lower, "proposal") || strings.Contains(lower, "rfc") || strings.Contains(lower, "decision"):
		return "proposal"
	case strings.Contains(lower, "status update") || strings.Contains(lower, "this week") || strings.Contains(lower, "blocked") || strings.Contains(lower, "working on"):
		return "status-update"
	case strings.Contains(lower, "architecture") || strings.Contains(lower, "pipeline") || strings.Contains(lower, "system") || strings.Contains(lower, "endpoint"):
		return "technical"
	case strings.Contains(lower, "discussion") || strings.Contains(lower, "post"):
		return "discussion"
	default:
		return "general"
	}
}

var adrMarkerRe = regexp.MustCompile(`\b(?:adr|architecture decision record)\b`)

type rawBlock struct {
	text      string
	fixedKind string // "", "code", or "heading"
}

var markdownHeadingRe = regexp.MustCompile(`^#{1,6}\s+\S`)

func isMarkdownHeadingLine(trimmed string) bool {
	return markdownHeadingRe.MatchString(trimmed)
}

func splitPreservingFixedBlocks(text string) []rawBlock {
	lines := strings.Split(text, "\n")
	var blocks []rawBlock
	var cur []string
	inCode := false

	flush := func(kind string) {
		joined := strings.TrimSpace(strings.Join(cur, "\n"))
		if joined != "" {
			blocks = append(blocks, rawBlock{text: joined, fixedKind: kind})
		}
		cur = nil
	}

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			if !inCode {
				flush("")
				inCode = true
				cur = append(cur, line)
			} else {
				cur = append(cur, line)
				flush("code")
				inCode = false
			}
			continue
		}
		if !inCode && isMarkdownHeadingLine(trimmed) {
			flush("")
			blocks = append(blocks, rawBlock{text: trimmed, fixedKind: "heading"})
			continue
		}
		cur = append(cur, line)
	}
	if inCode {
		flush("code")
	} else {
		flush("")
	}
	return blocks
}

func splitParagraphs(text string) []string {
	raw := regexp.MustCompile(`\n\s*\n`).Split(text, -1)
	var out []string
	for _, p := range raw {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

var sentenceBoundaryRe = regexp.MustCompile(`([.!?])\s+([A-Z0-9"'\(\[])`)

func splitIntoLinesOrSentences(text string) []string {
	lines := strings.Split(text, "\n")
	var out []string
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		// Keep headings or list items as single lines.
		if strings.HasPrefix(line, "#") || strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "* ") {
			out = append(out, line)
			continue
		}
		// Split multi-sentence lines cleanly so line mode works even on a single pasted paragraph.
		marked := sentenceBoundaryRe.ReplaceAllString(line, "$1\n$2")
		for _, part := range strings.Split(marked, "\n") {
			part = strings.TrimSpace(part)
			if part != "" {
				out = append(out, part)
			}
		}
	}
	return out
}
