package voice

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInitAndLoadProfile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "my-test-voice")
	prof, err := InitVoiceDir(dir, "TestWriter")
	if err != nil {
		t.Fatalf("InitVoiceDir: %v", err)
	}
	if prof.Name == "" || prof.ProfilePath == "" || !prof.BanEmDash {
		t.Fatalf("unexpected profile: %+v", prof)
	}
	if len(prof.BannedWords) == 0 {
		t.Fatalf("expected banned words parsed from starter profile")
	}
}

func TestDetectDocTypeADR(t *testing.T) {
	if got := DetectDocType("ADR: use a local SQLite database"); got != "adr" {
		t.Fatalf("DetectDocType(ADR) = %q, want adr", got)
	}
	if !IsNonChatDocType("adr") {
		t.Fatal("ADR should use non-chat document framing")
	}
}

func TestSplitUnitsParagraphAndLinePreservingCode(t *testing.T) {
	src := "First sentence. Second sentence.\n\n```go\nfmt.Println(\"keep\")\n```\n\nFinal paragraph here."

	paras := SplitUnits(src, UnitParagraph)
	if len(paras) != 3 {
		t.Fatalf("expected 3 paragraph units, got %d: %+v", len(paras), paras)
	}
	if !paras[1].IsFixed {
		t.Fatalf("expected code block unit to be fixed")
	}

	lines := SplitUnits(src, UnitLine)
	if len(lines) != 4 {
		t.Fatalf("expected 4 line units, got %d: %+v", len(lines), lines)
	}
	if lines[0].Original != "First sentence." || lines[1].Original != "Second sentence." {
		t.Fatalf("unexpected line split: %+v", lines)
	}
	if !lines[2].IsFixed || lines[2].FixedKind != "code" {
		t.Fatalf("expected code block fixed in line mode: %+v", lines[2])
	}
}

func TestSplitUnitsPreservesMarkdownHeadings(t *testing.T) {
	src := "# voicetune\n\nIntro paragraph.\n\n## Install\nRun the script.\n\n```bash\n# shell comment inside code block\necho ok\n```"
	units := SplitUnits(src, UnitParagraph)
	if len(units) != 5 {
		t.Fatalf("expected 5 units (heading, intro, heading, body, code), got %d: %+v", len(units), units)
	}
	if !units[0].IsFixed || units[0].FixedKind != "heading" || units[0].Original != "# voicetune" {
		t.Fatalf("expected unit 0 to be fixed heading, got %+v", units[0])
	}
	if units[1].IsFixed || units[1].Original != "Intro paragraph." {
		t.Fatalf("expected unit 1 to be draftable intro, got %+v", units[1])
	}
	if !units[2].IsFixed || units[2].FixedKind != "heading" || units[2].Original != "## Install" {
		t.Fatalf("expected unit 2 to be fixed heading, got %+v", units[2])
	}
	if units[3].IsFixed || units[3].Original != "Run the script." {
		t.Fatalf("expected unit 3 to be draftable body, got %+v", units[3])
	}
	if !units[4].IsFixed || units[4].FixedKind != "code" || !strings.Contains(units[4].Original, "# shell comment") {
		t.Fatalf("expected code block containing # comment to stay intact, got %+v", units[4])
	}
}

func TestHeuristicsAndEditRatio(t *testing.T) {
	prof := Profile{
		BanEmDash:   true,
		BannedWords: []string{"leverage", "robust"},
	}
	bad := CheckHeuristics("I want to leverage a robust solution — right now.", prof, "github-issue", []string{"synergy"})
	if bad.EmDashCount != 1 || len(bad.BannedWordHits) != 2 || !bad.StartsWithI {
		t.Fatalf("expected heuristic hits, got %+v", bad)
	}
	if bad.Score >= 0.6 {
		t.Fatalf("expected low score for bad text, got %v", bad.Score)
	}

	good := CheckHeuristics("Flipping the existing feature flag for five minutes gives real production signal without a deploy.", prof, "github-issue", nil)
	if good.Score != 1.0 || len(good.Issues) != 0 {
		t.Fatalf("expected clean score 1.0, got %+v", good)
	}

	ratio := WordEditRatio("we should ship this today", "we should ship this tomorrow")
	if ratio <= 0 || ratio >= 0.5 {
		t.Fatalf("unexpected edit ratio: %v", ratio)
	}
}

func TestStoreDeduplicationAndStatsTrend(t *testing.T) {
	st, err := OpenStoreAt(t.TempDir(), "test-id", "test")
	if err != nil {
		t.Fatal(err)
	}

	r1, added1, err := st.AddRule("Keep Slack messages short and direct", "slack", "feedback")
	if err != nil || !added1 {
		t.Fatalf("first AddRule = (%+v, %v, %v)", r1, added1, err)
	}
	r2, added2, err := st.AddRule("keep slack messages short and direct", "slack", "feedback")
	if err != nil || added2 || r2.Reinforcements != 2 {
		t.Fatalf("expected reinforcement on duplicate rule, got (%+v, %v, %v)", r2, added2, err)
	}

	// Simulate early misses followed by later first-try accepts.
	_ = st.RecordEvent(UnitEvent{DocType: "slack", Rounds: 3, FirstTryAccept: false, EditRatio: 0.4})
	_ = st.RecordEvent(UnitEvent{DocType: "slack", Rounds: 2, FirstTryAccept: false, EditRatio: 0.25})
	_ = st.RecordEvent(UnitEvent{DocType: "slack", Rounds: 1, FirstTryAccept: true, PickedRank: 1, EditRatio: 0.0})
	_ = st.RecordEvent(UnitEvent{DocType: "slack", Rounds: 1, FirstTryAccept: true, PickedRank: 1, EditRatio: 0.0})

	stats := st.Stats()
	if !stats.HasTrendComparison {
		t.Fatalf("expected trend comparison")
	}
	if stats.RecentFirstTryRate <= stats.EarlyFirstTryRate {
		t.Fatalf("expected improving first-try rate: early=%v recent=%v", stats.EarlyFirstTryRate, stats.RecentFirstTryRate)
	}
	if stats.RecentAvgRounds >= stats.EarlyAvgRounds {
		t.Fatalf("expected fewer rounds/unit: early=%v recent=%v", stats.EarlyAvgRounds, stats.RecentAvgRounds)
	}
}

func TestConvertUnitsLineToParagraphAndJoin(t *testing.T) {
	src := "First sentence. Second sentence.\n\nThird sentence. Fourth sentence."
	lines := SplitUnits(src, UnitLine)
	if len(lines) != 4 {
		t.Fatalf("expected 4 lines, got %d", len(lines))
	}
	// Accept first line, then switch remaining 3 lines back to paragraph mode.
	merged := ConvertUnits(lines[1:], UnitParagraph)
	if len(merged) != 2 {
		t.Fatalf("expected 2 merged paragraphs (remainder of p0 + full p1), got %d: %+v", len(merged), merged)
	}
	if merged[0].Original != "Second sentence." || merged[1].Original != "Third sentence. Fourth sentence." {
		t.Fatalf("unexpected merged units: %+v", merged)
	}

	all := append([]Unit{lines[0]}, merged...)
	accepted := []string{"Line one.", "Line two.", "Para two combined."}
	has := []bool{true, true, true}
	joined := JoinByParagraph(all, accepted, has, UnitParagraph)
	want := "Line one. Line two.\n\nPara two combined."
	if joined != want {
		t.Fatalf("JoinByParagraph = %q, want %q", joined, want)
	}
}

func TestHeuristicsHyphenatedAndPreferredPhrases(t *testing.T) {
	dir := t.TempDir()
	profileMD := `# Voice Profile
## Vocabulary
Avoid: "cutting-edge", "game-changer", "importantly"
- "However" — not banned; used selectively when contrasting tradeoffs
Preferred transitions: "more importantly", "that said"
`
	if err := os.WriteFile(filepath.Join(dir, "voice-profile.md"), []byte(profileMD), 0o644); err != nil {
		t.Fatal(err)
	}
	prof, err := Discover(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range prof.BannedWords {
		if w == "however" {
			t.Fatalf("expected 'however' (marked not banned) to be excluded from BannedWords: %+v", prof.BannedWords)
		}
	}

	// Hyphenated banned words should be caught.
	bad := CheckHeuristics("This cutting-edge game-changer solves everything.", prof, "general", nil)
	if len(bad.BannedWordHits) != 2 {
		t.Fatalf("expected 2 hyphenated banned word hits, got %+v", bad.BannedWordHits)
	}

	// Preferred phrase "more importantly" should NOT falsely trigger banned word "importantly".
	good := CheckHeuristics("However, more importantly, this keeps the diff small.", prof, "general", nil)
	if len(good.BannedWordHits) != 0 {
		t.Fatalf("unexpected false-positive banned words: %+v", good.BannedWordHits)
	}
}

func TestStoreRemovePhraseAndNonNilJSON(t *testing.T) {
	st, err := OpenStoreAt(t.TempDir(), "json-test", "test")
	if err != nil {
		t.Fatal(err)
	}
	snap := st.Snapshot()
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"rules":null`) || strings.Contains(string(raw), `"rejected_phrases":null`) {
		t.Fatalf("expected empty JSON arrays instead of null: %s", raw)
	}

	if err := st.AddRejectedPhrases([]string{"synergy"}); err != nil {
		t.Fatal(err)
	}
	removed, err := st.RemoveRejectedPhrase("SYNERGY")
	if err != nil || !removed {
		t.Fatalf("RemoveRejectedPhrase = (%v, %v), want (true, nil)", removed, err)
	}
	if len(st.Snapshot().RejectedPhrases) != 0 {
		t.Fatalf("expected rejected_phrases to be empty after removal")
	}
}
