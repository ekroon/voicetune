package cli

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ekroon/voicetune/internal/engine"
)

func TestInitAndRulesCLI(t *testing.T) {
	t.Setenv("VOICETUNE_CONFIG_DIR", t.TempDir())
	voiceDir := filepath.Join(t.TempDir(), "starter-voice")

	var out, errBuf bytes.Buffer
	code := Run([]string{"init", "--name", "SampleVoice", voiceDir}, "test", strings.NewReader(""), &out, &errBuf)
	if code != 0 {
		t.Fatalf("init exit %d, stderr: %s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "Initialized voice profile") {
		t.Fatalf("unexpected init output: %s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	code = Run([]string{"rules", "--voice", voiceDir, "add", "--type", "slack", "Keep updates under 3 lines"}, "test", strings.NewReader(""), &out, &errBuf)
	if code != 0 {
		t.Fatalf("rules add exit %d, stderr: %s", code, errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	code = Run([]string{"rules", "--voice", voiceDir, "list"}, "test", strings.NewReader(""), &out, &errBuf)
	if code != 0 || !strings.Contains(out.String(), "Keep updates under 3 lines") {
		t.Fatalf("rules list exit %d, out=%q err=%q", code, out.String(), errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	code = Run([]string{"stats", "--voice", voiceDir}, "test", strings.NewReader(""), &out, &errBuf)
	if code != 0 || !strings.Contains(out.String(), "Learned rules:") || !strings.Contains(out.String(), "1") {
		t.Fatalf("stats exit %d, out=%q err=%q", code, out.String(), errBuf.String())
	}

	// Interleaved flags: trailing --json and global --voice before subcommand.
	out.Reset()
	errBuf.Reset()
	code = Run([]string{"--voice=" + voiceDir, "rules", "list", "--json"}, "test", strings.NewReader(""), &out, &errBuf)
	if code != 0 || !strings.Contains(out.String(), `"rules"`) || !strings.Contains(out.String(), `"rejected_phrases": []`) {
		t.Fatalf("interleaved rules list --json exit %d, out=%q err=%q", code, out.String(), errBuf.String())
	}

	// Re-running init reports already initialized without clobbering.
	out.Reset()
	errBuf.Reset()
	code = Run([]string{"init", voiceDir}, "test", strings.NewReader(""), &out, &errBuf)
	if code != 0 || !strings.Contains(out.String(), "already initialized") {
		t.Fatalf("re-init exit %d, out=%q err=%q", code, out.String(), errBuf.String())
	}
}

func TestSubcommandTypoGuard(t *testing.T) {
	var out, errBuf bytes.Buffer
	code := Run([]string{"drfat"}, "test", strings.NewReader(""), &out, &errBuf)
	if code == 0 {
		t.Fatalf("expected non-zero exit for typo 'drfat'")
	}
	if !strings.Contains(errBuf.String(), `did you mean "draft"`) {
		t.Fatalf("expected typo suggestion in stderr, got: %q", errBuf.String())
	}
}

func TestUpgradeHelpCLI(t *testing.T) {
	var out, errBuf bytes.Buffer
	code := Run([]string{"upgrade", "--help"}, "v0.1.3", strings.NewReader(""), &out, &errBuf)
	if code != 0 {
		t.Fatalf("upgrade --help exit %d, stderr: %s", code, errBuf.String())
	}
	if !strings.Contains(errBuf.String(), "voicetune upgrade") {
		t.Fatalf("unexpected upgrade help: %q", errBuf.String())
	}
}

func TestParseEditCommand(t *testing.T) {
	cases := []struct {
		in         string
		wantMode   string
		wantIdx    int
		wantInline string
		wantReason string
		wantLearn  engine.LearnMode
		wantOK     bool
	}{
		{"e", "edit", 1, "", "", engine.LearnModeAuto, true},
		{"e2", "edit", 2, "", "", engine.LearnModeAuto, true},
		{"e 3", "edit", 3, "", "", engine.LearnModeAuto, true},
		{"ed", "editor", 1, "", "", engine.LearnModeAuto, true},
		{"ed2", "editor", 2, "", "", engine.LearnModeAuto, true},
		{"ed 2", "editor", 2, "", "", engine.LearnModeAuto, true},
		{"e Flip it for five minutes.", "edit", 1, "Flip it for five minutes.", "", engine.LearnModeAuto, true},
		{"w Keep it plain. | simpler words", "write", 1, "Keep it plain.", "simpler words", engine.LearnModeForce, true},
		{"w Different scope here. | content", "write", 1, "Different scope here.", "", engine.LearnModeSkip, true},
		{"e Shorter intro. | less hype", "edit", 1, "Shorter intro.", "less hype", engine.LearnModeForce, true},
		{"make it shorter", "", 0, "", "", engine.LearnModeAuto, false},
	}
	for _, tc := range cases {
		mode, idx, inline, reason, lm, ok := parseEditCommand(tc.in)
		if ok != tc.wantOK || mode != tc.wantMode || idx != tc.wantIdx || inline != tc.wantInline || reason != tc.wantReason || lm != tc.wantLearn {
			t.Fatalf("parseEditCommand(%q) = (%q,%d,%q,%q,%q,%v), want (%q,%d,%q,%q,%q,%v)",
				tc.in, mode, idx, inline, reason, lm, ok, tc.wantMode, tc.wantIdx, tc.wantInline, tc.wantReason, tc.wantLearn, tc.wantOK)
		}
	}
}
