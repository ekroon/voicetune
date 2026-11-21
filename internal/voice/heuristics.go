package voice

import (
	"fmt"
	"math"
	"regexp"
	"strings"
)

// HeuristicReport captures fast, deterministic style checks on a candidate draft.
type HeuristicReport struct {
	Score           float64  `json:"score"` // 0.0 - 1.0
	EmDashCount     int      `json:"em_dash_count"`
	BannedWordHits  []string `json:"banned_word_hits,omitempty"`
	StartsWithI     bool     `json:"starts_with_i"`
	FirstPersonHead bool     `json:"first_person_heading"`
	Issues          []string `json:"issues,omitempty"`
	WordCount       int      `json:"word_count"`
}

var (
	wordTokenRe   = regexp.MustCompile(`[A-Za-z]+(?:[-'][A-Za-z]+)*`)
	startsWithIRe = regexp.MustCompile(`^[\s"'(\[]*i\b`)
	iHeadingRe    = regexp.MustCompile(`(?i)\bi\b`)
)

// CheckHeuristics evaluates deterministic voice constraints against a piece of text.
func CheckHeuristics(text string, profile Profile, docType string, extraBanned []string) HeuristicReport {
	trimmed := strings.TrimSpace(text)
	lower := strings.ToLower(trimmed)
	tokens := wordTokenRe.FindAllString(lower, -1)

	// Mask out explicitly preferred phrases (e.g. "more importantly") before scanning for banned tokens
	// so single-word overlap (like "importantly") never triggers a false positive.
	scanLower := lower
	for _, pref := range profile.PreferredPhrases {
		pref = strings.ToLower(strings.TrimSpace(pref))
		if pref != "" && strings.Contains(pref, " ") {
			scanLower = strings.ReplaceAll(scanLower, pref, " ")
		}
	}
	scanTokens := wordTokenRe.FindAllString(scanLower, -1)

	rep := HeuristicReport{
		Score:     1.0,
		WordCount: len(tokens),
	}

	if profile.BanEmDash {
		rep.EmDashCount = strings.Count(trimmed, "—")
		if rep.EmDashCount > 0 {
			rep.Score -= math.Min(0.40, 0.25*float64(rep.EmDashCount))
			rep.Issues = append(rep.Issues, fmt.Sprintf("%d em-dash", rep.EmDashCount))
		}
	}

	seenHit := make(map[string]struct{})
	checkWord := func(term string) {
		term = strings.ToLower(strings.TrimSpace(term))
		if term == "" {
			return
		}
		if _, dup := seenHit[term]; dup {
			return
		}
		matched := false
		if strings.Contains(term, " ") {
			matched = strings.Contains(scanLower, term)
		} else {
			for _, tok := range scanTokens {
				if tok == term {
					matched = true
					break
				}
			}
		}
		if matched {
			seenHit[term] = struct{}{}
			rep.BannedWordHits = append(rep.BannedWordHits, term)
		}
	}

	for _, w := range profile.BannedWords {
		checkWord(w)
	}
	for _, w := range extraBanned {
		checkWord(w)
	}
	if len(rep.BannedWordHits) > 0 {
		rep.Score -= math.Min(0.45, 0.18*float64(len(rep.BannedWordHits)))
		rep.Issues = append(rep.Issues, "avoid: "+strings.Join(rep.BannedWordHits, ", "))
	}

	if IsNonChatDocType(docType) {
		if strings.HasPrefix(trimmed, "#") && iHeadingRe.MatchString(trimmed) {
			rep.FirstPersonHead = true
			rep.Score -= 0.20
			rep.Issues = append(rep.Issues, "first-person heading")
		}
		if startsWithIRe.MatchString(lower) {
			rep.StartsWithI = true
			rep.Score -= 0.10
			rep.Issues = append(rep.Issues, "starts with 'I'")
		}
	}

	if rep.Score < 0 {
		rep.Score = 0
	}
	rep.Score = math.Round(rep.Score*100) / 100
	return rep
}

// WordEditRatio computes a normalized Levenshtein distance [0, 1] on lowercased words.
func WordEditRatio(a, b string) float64 {
	wa := wordTokenRe.FindAllString(strings.ToLower(a), -1)
	wb := wordTokenRe.FindAllString(strings.ToLower(b), -1)
	if len(wa) == 0 && len(wb) == 0 {
		return 0
	}
	maxLen := len(wa)
	if len(wb) > maxLen {
		maxLen = len(wb)
	}
	dist := levenshteinWords(wa, wb)
	return math.Round((float64(dist)/float64(maxLen))*1000) / 1000
}

func levenshteinWords(a, b []string) int {
	if len(a) == 0 {
		return len(b)
	}
	if len(b) == 0 {
		return len(a)
	}
	prev := make([]int, len(b)+1)
	curr := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		curr[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			del := prev[j] + 1
			ins := curr[j-1] + 1
			sub := prev[j-1] + cost
			curr[j] = min(del, min(ins, sub))
		}
		prev, curr = curr, prev
	}
	return prev[len(b)]
}

// LexicalOverlap returns Jaccard word overlap in [0, 1] as a fast fallback for semantic retrieval.
func LexicalOverlap(a, b string) float64 {
	setA := tokenSet(a)
	setB := tokenSet(b)
	if len(setA) == 0 || len(setB) == 0 {
		return 0
	}
	inter := 0
	for w := range setA {
		if _, ok := setB[w]; ok {
			inter++
		}
	}
	union := len(setA) + len(setB) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

func tokenSet(s string) map[string]struct{} {
	out := make(map[string]struct{})
	for _, w := range wordTokenRe.FindAllString(strings.ToLower(s), -1) {
		if len(w) <= 2 {
			continue
		}
		out[w] = struct{}{}
	}
	return out
}

// CosineSimilarity computes cosine similarity between two equal-length vectors.
func CosineSimilarity(a, b []float64) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, normA, normB float64
	for i := range a {
		dot += a[i] * b[i]
		normA += a[i] * a[i]
		normB += b[i] * b[i]
	}
	if normA == 0 || normB == 0 {
		return 0
	}
	return dot / (math.Sqrt(normA) * math.Sqrt(normB))
}
