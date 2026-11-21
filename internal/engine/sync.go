package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ekroon/voicetune/internal/copilot"
	"github.com/ekroon/voicetune/internal/voice"
)

// FileChange describes one proposed surgical update to a voice profile, skill, agent, or sample file.
type FileChange struct {
	Target     string `json:"target"` // "voice-profile", "skill", "agent", "sample"
	Path       string `json:"path"`
	Reason     string `json:"reason"`
	OldContent string `json:"-"`
	NewContent string `json:"new_content,omitempty"`
	Diff       string `json:"diff"`
	IsNewFile  bool   `json:"is_new_file"`
}

// ReloadProfile refreshes the in-memory voice profile from disk (e.g. after ApplySync).
func (e *Engine) ReloadProfile() error {
	if e.Profile.RootDir == "" {
		return nil
	}
	reloaded, err := voice.Load(e.Profile.RootDir)
	if err != nil {
		return err
	}
	e.Profile = reloaded
	return nil
}

// SyncPlan bundles all proposed updates ready for preview or application.
type SyncPlan struct {
	VoiceName       string       `json:"voice_name"`
	VoiceRoot       string       `json:"voice_root"`
	RulesConsidered int          `json:"rules_considered"`
	PairsConsidered int          `json:"pairs_considered"`
	Summary         string       `json:"summary"`
	Changes         []FileChange `json:"changes"`
	ReinstallHint   string       `json:"reinstall_hint,omitempty"`
}

// SyncOptions controls what PlanSync considers.
type SyncOptions struct {
	IncludeSkill  bool
	IncludeAgent  bool
	IncludeSample bool
	SampleName    string
	SampleContent string
}

// PlanSync analyzes learned rules and golden pairs to propose surgical updates
// to voice-profile.md, SKILL.md, and *.agent.md without destroying existing content.
func (e *Engine) PlanSync(ctx context.Context, opts SyncOptions) (SyncPlan, error) {
	snap := e.Store.Snapshot()
	plan := SyncPlan{
		VoiceName:       e.Profile.Name,
		VoiceRoot:       e.Profile.RootDir,
		RulesConsidered: len(snap.Rules),
		PairsConsidered: len(snap.GoldenPairs),
	}
	if e.Profile.ReinstallScript != "" {
		plan.ReinstallHint = fmt.Sprintf("bash %s", e.Profile.ReinstallScript)
	}

	if len(snap.Rules) == 0 && len(snap.GoldenPairs) == 0 && len(snap.RejectedPhrases) == 0 && strings.TrimSpace(opts.SampleContent) == "" {
		plan.Summary = "No learned rules, edits, or samples yet. Run `voicetune draft` or `voicetune feedback` first."
		return plan, nil
	}

	writerModel, _, _, err := e.resolveModels(ctx)
	if err != nil {
		return plan, err
	}

	var learnings strings.Builder
	if len(snap.Rules) > 0 {
		learnings.WriteString("## Learned Style Rules\n")
		for _, r := range snap.Rules {
			_, _ = fmt.Fprintf(&learnings, "- [%s, x%d] %s\n", r.DocType, r.Reinforcements, r.Text)
		}
	}
	if len(snap.RejectedPhrases) > 0 {
		learnings.WriteString("\n## Learned Avoided Words/Phrases\n")
		learnings.WriteString("- " + strings.Join(snap.RejectedPhrases, ", ") + "\n")
	}
	if len(snap.Rules) == 0 && len(snap.RejectedPhrases) == 0 && len(snap.GoldenPairs) > 0 {
		// Only when no distilled rules exist yet, distill high-level patterns from golden pairs
		// without passing raw draft prose into the profile/skill/agent files.
		learnings.WriteString("## Abstract Style Tendencies (from edits — DO NOT quote any draft text)\n")
		start := 0
		if len(snap.GoldenPairs) > 6 {
			start = len(snap.GoldenPairs) - 6
		}
		for _, p := range snap.GoldenPairs[start:] {
			_, _ = fmt.Fprintf(&learnings, "- (%s) User preferred shorter/more natural phrasing over AI draft (note: %s)\n", p.DocType, p.Note)
		}
	}

	type targetSpec struct {
		kind    string
		path    string
		content string
		enabled bool
	}
	targets := []targetSpec{
		{kind: "voice-profile", path: e.Profile.ProfilePath, content: e.Profile.ProfileText, enabled: e.Profile.ProfilePath != ""},
		{kind: "skill", path: e.Profile.SkillPath, content: e.Profile.SkillText, enabled: opts.IncludeSkill && e.Profile.SkillPath != ""},
		{kind: "agent", path: e.Profile.AgentPath, content: e.Profile.AgentText, enabled: opts.IncludeAgent && e.Profile.AgentPath != ""},
	}

	type targetResult struct {
		change *FileChange
		reason string
		err    error
	}
	results := make([]targetResult, len(targets))
	var wg sync.WaitGroup
	learningText := learnings.String()

	for i, t := range targets {
		if !t.enabled {
			continue
		}
		wg.Add(1)
		go func(idx int, spec targetSpec) {
			defer wg.Done()
			updated, reason, err := e.proposeFileUpdate(ctx, writerModel, spec.kind, spec.content, learningText)
			if err != nil {
				results[idx] = targetResult{err: fmt.Errorf("plan %s update: %w", spec.kind, err)}
				return
			}
			updated = strings.TrimRight(updated, "\n") + "\n"
			oldNorm := strings.TrimRight(spec.content, "\n")
			if oldNorm != "" {
				oldNorm += "\n"
			}
			if updated == oldNorm {
				return
			}
			diff := simpleUnifiedDiff(filepath.Base(spec.path), oldNorm, updated)
			results[idx] = targetResult{
				change: &FileChange{
					Target:     spec.kind,
					Path:       spec.path,
					Reason:     reason,
					OldContent: oldNorm,
					NewContent: updated,
					Diff:       diff,
					IsNewFile:  oldNorm == "",
				},
				reason: reason,
			}
		}(i, t)
	}
	wg.Wait()

	var reasons []string
	for _, r := range results {
		if r.err != nil {
			return plan, r.err
		}
		if r.change != nil {
			plan.Changes = append(plan.Changes, *r.change)
			if r.reason != "" {
				reasons = append(reasons, fmt.Sprintf("%s: %s", r.change.Target, r.reason))
			}
		}
	}

	// Optionally add a new writing sample file.
	if opts.IncludeSample && strings.TrimSpace(opts.SampleContent) != "" && e.Profile.SamplesDir != "" {
		name := sanitizeSlug(opts.SampleName)
		if name == "" {
			name = "sample-voicetune-" + time.Now().Format("20060102-1504")
		}
		if !strings.HasSuffix(name, ".md") {
			name += ".md"
		}
		samplePath := filepath.Join(e.Profile.SamplesDir, name)
		content := strings.TrimSpace(opts.SampleContent) + "\n"
		plan.Changes = append(plan.Changes, FileChange{
			Target:     "sample",
			Path:       samplePath,
			Reason:     "Add accepted writing sample to anchor future drafts",
			NewContent: content,
			Diff:       simpleUnifiedDiff(name, "", content),
			IsNewFile:  true,
		})
	}

	if len(plan.Changes) == 0 {
		plan.Summary = "Voice files already reflect the learned preferences; no edits needed."
	} else {
		plan.Summary = strings.Join(reasons, "; ")
		if plan.Summary == "" {
			plan.Summary = fmt.Sprintf("Proposed updates to %d file(s).", len(plan.Changes))
		}
	}
	return plan, nil
}

// ApplySync writes all file changes in a SyncPlan atomically to disk.
func ApplySync(plan SyncPlan) ([]string, error) {
	var written []string
	for _, ch := range plan.Changes {
		if ch.Path == "" {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(ch.Path), 0o755); err != nil {
			return written, fmt.Errorf("create dir for %s: %w", ch.Path, err)
		}
		tmp := ch.Path + ".voicetune.tmp"
		if err := os.WriteFile(tmp, []byte(ch.NewContent), 0o644); err != nil {
			return written, fmt.Errorf("write %s: %w", ch.Path, err)
		}
		if err := os.Rename(tmp, ch.Path); err != nil {
			_ = os.Remove(tmp)
			return written, fmt.Errorf("commit %s: %w", ch.Path, err)
		}
		written = append(written, ch.Path)
	}
	return written, nil
}

func (e *Engine) proposeFileUpdate(ctx context.Context, model, kind, currentContent, learnings string) (string, string, error) {
	sys := `You perform surgical, minimal updates to a writing-voice markdown file (voice-profile.md, SKILL.md, or *.agent.md) based on newly learned user preferences.
Strict rules:
- Preserve ALL existing sections, YAML frontmatter, tone, and structure.
- Only integrate abstract, domain-agnostic writing-style rules that are genuinely new and not already stated.
- NEVER copy or quote private/topic-specific draft excerpts, internal system/company names, or truncated text into the file.
- NEVER add a "Golden edits" section.
- If a new rule refines or narrows an existing bullet, reconcile that bullet cleanly instead of appending a contradictory bullet.
- Keep edits brief; do not bloat the document or rewrite unrelated sections.
- If the file already covers all learned rules (or none apply to this file type), set "changed": false and omit "content".
Return valid JSON only: {"changed": true|false, "reason": "one short sentence", "content": "full updated markdown when changed=true"}.`

	prompt := fmt.Sprintf(
		"File kind: %s\n\nExisting file content:\n```markdown\n%s\n```\n\nNew learnings to integrate:\n%s",
		kind,
		currentContent,
		learnings,
	)

	raw, err := e.Client.Complete(ctx, copilot.CompleteRequest{
		Model:     model,
		System:    sys,
		Prompt:    prompt,
		MaxTokens: 4000,
		JSONMode:  true,
	})
	if err != nil {
		return currentContent, "", err
	}

	var parsed struct {
		Changed bool   `json:"changed"`
		Reason  string `json:"reason"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal([]byte(stripCodeFence(raw)), &parsed); err != nil {
		return currentContent, "", fmt.Errorf("parse sync proposal JSON: %w", err)
	}
	if !parsed.Changed || strings.TrimSpace(parsed.Content) == "" {
		return currentContent, parsed.Reason, nil
	}
	return parsed.Content, strings.TrimSpace(parsed.Reason), nil
}

// simpleUnifiedDiff computes a compact line-level unified diff using LCS.
func simpleUnifiedDiff(name, oldText, newText string) string {
	oldLines := splitDiffLines(oldText)
	newLines := splitDiffLines(newText)

	m, n := len(oldLines), len(newLines)
	dp := make([][]int, m+1)
	for i := range dp {
		dp[i] = make([]int, n+1)
	}
	for i := m - 1; i >= 0; i-- {
		for j := n - 1; j >= 0; j-- {
			if oldLines[i] == newLines[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else if dp[i+1][j] >= dp[i][j+1] {
				dp[i][j] = dp[i+1][j]
			} else {
				dp[i][j] = dp[i][j+1]
			}
		}
	}

	type diffOp struct {
		kind byte // ' ', '-', '+'
		line string
	}
	var ops []diffOp
	i, j := 0, 0
	for i < m && j < n {
		if oldLines[i] == newLines[j] {
			ops = append(ops, diffOp{' ', oldLines[i]})
			i++
			j++
		} else if dp[i+1][j] >= dp[i][j+1] {
			ops = append(ops, diffOp{'-', oldLines[i]})
			i++
		} else {
			ops = append(ops, diffOp{'+', newLines[j]})
			j++
		}
	}
	for ; i < m; i++ {
		ops = append(ops, diffOp{'-', oldLines[i]})
	}
	for ; j < n; j++ {
		ops = append(ops, diffOp{'+', newLines[j]})
	}

	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "--- a/%s\n+++ b/%s\n", name, name)
	const contextLines = 2
	changed := make([]bool, len(ops))
	for idx, op := range ops {
		if op.kind != ' ' {
			for k := max(0, idx-contextLines); k <= min(len(ops)-1, idx+contextLines); k++ {
				changed[k] = true
			}
		}
	}
	inHunk := false
	for idx, op := range ops {
		if changed[idx] {
			if !inHunk {
				b.WriteString("@@\n")
				inHunk = true
			}
			b.WriteByte(op.kind)
			b.WriteString(op.line)
			b.WriteByte('\n')
		} else {
			inHunk = false
		}
	}
	return b.String()
}

func splitDiffLines(s string) []string {
	if s == "" {
		return nil
	}
	s = strings.TrimSuffix(s, "\n")
	return strings.Split(s, "\n")
}

func sanitizeSlug(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	lastDash := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}
