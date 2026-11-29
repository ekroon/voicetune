package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ekroon/voicetune/internal/copilot"
	"github.com/ekroon/voicetune/internal/voice"
)

type stubCreds struct{ url string }

func (s stubCreds) Credentials(context.Context) (copilot.Credentials, error) {
	return copilot.Credentials{Token: "tok", BaseURL: s.url}, nil
}

func newTestEngine(t *testing.T) (*Engine, string) {
	return newTestEngineWithWriter(t, nil)
}

func newTestEngineWithWriter(t *testing.T, writer func(system, prompt string, maxTokens int) string) (*Engine, string) {
	t.Helper()
	voiceDir := filepath.Join(t.TempDir(), "voice")
	prof, err := voice.InitVoiceDir(voiceDir, "demo")
	if err != nil {
		t.Fatal(err)
	}
	store, err := voice.OpenStoreAt(t.TempDir(), prof.ID, prof.Name)
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []copilot.ModelInfo{
					{ID: "claude-sonnet-5.5", SupportedEndpoints: []string{"/chat/completions"}, ModelPickerEnabled: true},
					{ID: "gpt-5.6-luna", SupportedEndpoints: []string{"/responses"}, ModelPickerEnabled: true},
					{ID: "gpt-6-luna-decisions", SupportedEndpoints: []string{"/v1/decisions"}},
					{ID: "text-embedding-3-small"},
				},
			})
		case "/chat/completions":
			var req struct {
				Messages []struct {
					Content string `json:"content"`
				} `json:"messages"`
				MaxTokens int `json:"max_tokens"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if writer != nil {
				content := writer(req.Messages[0].Content, req.Messages[1].Content, req.MaxTokens)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"choices": []map[string]any{{"finish_reason": "stop", "message": map[string]any{"content": content}}},
				})
				return
			}
			msgs, _ := json.Marshal(req.Messages)
			if strings.Contains(string(msgs), "New learnings to integrate") {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"choices": []map[string]any{{
						"message": map[string]any{
							"content": `{"changed": true, "reason": "Add learned rule on short Slack messages", "content": "# Voice Profile (demo)\n\n## Learned Tweaks\n- Keep Slack messages short and direct.\n"}`,
						},
					}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"message": map[string]any{
						"content": `{"options":[
							{"angle":"corporate","text":"We should leverage a robust feature flag — to streamline rollout."},
							{"angle":"direct","text":"Flip the feature flag we already have for 5 minutes and see what breaks in production."},
							{"angle":"conversational","text":"Maybe we can just switch the existing feature flag on for 5 minutes to get real data."}
						]}`,
					},
				}},
			})
		case "/responses":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"output_text": `{"rules":[{"rule":"Keep Slack messages under 3 sentences","doc_type":"slack"}],"avoid_phrases":["synergy"]}`,
			})
		case "/v1/decisions":
			var req struct {
				Input string `json:"input"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			score := 0.92
			if strings.Contains(req.Input, "leverage") {
				score = 0.25
			} else if strings.Contains(req.Input, "Maybe") {
				score = 0.85
			}
			_ = json.NewEncoder(w).Encode(copilot.DecisionResponse{
				Model: "gpt-6-luna",
				Answers: []copilot.DecisionAnswer{
					{Type: "score", Name: "human_naturalness", Score: score},
					{Type: "score", Name: "voice_match", Score: score},
					{Type: "predicate", Name: "no_ai_cliches", Probability: score},
					{Type: "predicate", Name: "doc_type_fit", Probability: score},
				},
			})
		case "/embeddings":
			var req struct {
				Input []string `json:"input"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			data := make([]map[string]any, len(req.Input))
			for i := range req.Input {
				data[i] = map[string]any{"index": i, "embedding": []float64{1, 0, 0}}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	client := &copilot.Client{Provider: stubCreds{url: srv.URL}, HTTPClient: srv.Client()}
	return New(client, prof, store, ""), voiceDir
}

func TestProposeRanksCleanOptionFirstViaDecisionsAPI(t *testing.T) {
	eng, _ := newTestEngine(t)
	res, err := eng.Propose(context.Background(), ProposeRequest{
		Idea:         "flip feature flag for 5 mins instead of big deploy",
		DocType:      "proposal",
		UnitMode:     voice.UnitParagraph,
		OptionsCount: 3,
	})
	if err != nil {
		t.Fatalf("Propose error: %v", err)
	}
	if len(res.Options) != 3 {
		t.Fatalf("expected 3 options, got %d", len(res.Options))
	}
	if res.ScorerModel != "gpt-6-luna-decisions" {
		t.Fatalf("expected scorer gpt-6-luna-decisions, got %q", res.ScorerModel)
	}
	if strings.Contains(res.Options[0].Text, "leverage") {
		t.Fatalf("expected corporate option ranked last, not first: %+v", res.Options[0])
	}
	if res.Options[0].Score <= res.Options[2].Score {
		t.Fatalf("expected descending scores, got %d vs %d", res.Options[0].Score, res.Options[2].Score)
	}
}

func TestLearnAndSyncPipeline(t *testing.T) {
	eng, voiceDir := newTestEngine(t)
	ctx := context.Background()
	if err := os.WriteFile(filepath.Join(voiceDir, "SKILL.md"), []byte("# Legacy usage instructions\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	agentDir := filepath.Join(voiceDir, "agents")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "legacy.agent.md"), []byte("# Legacy agent instructions\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	profileWithLegacyFiles, err := voice.Load(voiceDir)
	if err != nil {
		t.Fatal(err)
	}
	eng.Profile = profileWithLegacyFiles

	lr, err := eng.LearnFromFeedback(ctx, "too long for slack, keep it short", "slack", "Some long proposal")
	if err != nil {
		t.Fatalf("LearnFromFeedback error: %v", err)
	}
	if len(lr.AddedRules) != 1 || len(lr.AvoidedPhrases) != 1 {
		t.Fatalf("unexpected learn result: %+v", lr)
	}

	// High-divergence edit without a reason requests clarification instead of guessing a rule.
	clarifyRes, err := eng.LearnFromEdit(ctx, "We should utilize this feature.", "Just flip the flag for 5 minutes.", "slack", "")
	if err != nil {
		t.Fatalf("LearnFromEdit error: %v", err)
	}
	if !clarifyRes.NeedsClarification || clarifyRes.SavedGoldenPair {
		t.Fatalf("expected high-divergence unexplained edit to request clarification, got %+v", clarifyRes)
	}

	// Explicit skip mode skips saving both golden pairs and rules.
	skipRes, err := eng.LearnFromEditWithMode(ctx, "We should utilize this feature.", "Just flip the flag for 5 minutes.", "slack", "", LearnModeSkip)
	if err != nil {
		t.Fatalf("LearnFromEditWithMode skip error: %v", err)
	}
	if !skipRes.SkippedLearning || skipRes.SavedGoldenPair {
		t.Fatalf("expected skip mode to skip learning, got %+v", skipRes)
	}

	// Providing a reason in 1 step (or LearnModeForce) learns immediately.
	editRes, err := eng.LearnFromEdit(ctx, "We should utilize this feature.", "Just flip the flag for 5 minutes.", "slack", "be direct instead of abstract")
	if err != nil {
		t.Fatalf("LearnFromEdit with reason error: %v", err)
	}
	if !editRes.SavedGoldenPair || editRes.NeedsClarification {
		t.Fatalf("expected golden pair saved when reason is provided, got %+v", editRes)
	}

	// Small phrasing tweak learns automatically without needing clarification.
	smallRes, err := eng.LearnFromEdit(ctx, "Flip the feature flag for five minutes and watch what happens.", "Flip the feature flag for 5 minutes and see what happens.", "slack", "")
	if err != nil {
		t.Fatalf("LearnFromEdit small edit error: %v", err)
	}
	if smallRes.NeedsClarification || !smallRes.SavedGoldenPair {
		t.Fatalf("expected small style edit to learn automatically, got %+v", smallRes)
	}

	plan, err := eng.PlanSync(ctx, SyncOptions{})
	if err != nil {
		t.Fatalf("PlanSync error: %v", err)
	}
	if len(plan.Changes) != 1 || !strings.Contains(plan.Changes[0].Diff, "+- Keep Slack messages short") {
		t.Fatalf("unexpected sync plan: %+v", plan)
	}
	if plan.Changes[0].Target != "voice-profile" || plan.Changes[0].Path != eng.Profile.ProfilePath {
		t.Fatalf("sync must update only voice profile data, got %+v", plan.Changes)
	}

	written, err := ApplySync(plan)
	if err != nil || len(written) != 1 {
		t.Fatalf("ApplySync = (%v, %v)", written, err)
	}
	raw, err := os.ReadFile(eng.Profile.ProfilePath)
	if err != nil || !strings.Contains(string(raw), "Keep Slack messages short") {
		t.Fatalf("updated profile missing expected rule: %q (err=%v)", string(raw), err)
	}
}

func TestRewriteGuidanceKeepsBackgroundReadOnly(t *testing.T) {
	guidance := buildRewriteGuidance(RewriteRequest{
		Purpose:           "explain the decision",
		Audience:          "engineers",
		BackgroundContext: "migration background that must not be copied",
		Preserve:          []string{"keep API v2"},
		Constraints:       []string{"use two bullets"},
		Length:            "short",
		Format:            "bullets",
	})
	for _, want := range []string{
		"Purpose: \"explain the decision\"",
		"Audience: \"engineers\"",
		"migration background that must not be copied",
		"never copy or summarize this block",
		"\"keep API v2\"",
		"\"use two bullets\"",
		"Desired length: \"short\"",
		"Output format: \"bullets\"",
	} {
		if !strings.Contains(guidance, want) {
			t.Errorf("rewrite guidance missing %q:\n%s", want, guidance)
		}
	}
}

func TestRewriteRequiresSource(t *testing.T) {
	eng := &Engine{}
	if _, err := eng.Rewrite(context.Background(), RewriteRequest{}); err == nil {
		t.Fatal("expected empty rewrite source to be rejected")
	}
}

func TestRewriteWholeDocument(t *testing.T) {
	source := "# Example storage\n\n## Context\n\n" +
		strings.Repeat("The example app stores local notes and uses an explicit schema. ", 60) +
		"\n\n## Decision\n\nUse SQLite.\n\n```sql\nCREATE TABLE notes (id INTEGER PRIMARY KEY);\n```\n\n" +
		"## Consequences\n\nKeep migrations explicit and retain the final section."
	background := strings.Repeat("Readers already know SQL. ", 100) + "Do not include this background."
	eng, _ := newTestEngineWithWriter(t, func(system, prompt string, maxTokens int) string {
		if strings.Contains(system, "output a single concise paragraph") || !strings.Contains(system, "ENTIRE source document") {
			t.Errorf("whole-document rewrite has incorrect granularity instructions:\n%s", system)
		}
		if !strings.Contains(system, "ADRs record durable technical direction") {
			t.Error("ADR instructions missing")
		}
		for _, want := range []string{source, background, "engineers", "record the decision", "Markdown", "no new facts", "SQLite"} {
			if !strings.Contains(prompt, want) {
				t.Errorf("full rewrite context missing %q", want)
			}
		}
		if !strings.Contains(prompt, "never copy or summarize this block") {
			t.Error("missing read-only background instructions")
		}
		// Two complete long documents with JSON escaping must fit, not just one paragraph.
		if maxTokens < 2*len(source) || maxTokens > 32768 {
			t.Errorf("insufficient or excessive output budget: %d", maxTokens)
		}
		out, _ := json.Marshal(map[string]any{"options": []rawOption{
			{Angle: "direct", Text: source},
			{Angle: "tight", Text: strings.Replace(source, "The example app", "The app", 1)},
		}})
		return string(out)
	})
	res, err := eng.Rewrite(context.Background(), RewriteRequest{
		Source: source, DocType: "adr", Purpose: "record the decision", Audience: "engineers",
		BackgroundContext: background, Preserve: []string{"SQLite"}, Constraints: []string{"no new facts"},
		Format: "Markdown", OptionsCount: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Options) != 2 {
		t.Fatalf("got %d options, want 2", len(res.Options))
	}
	for _, opt := range res.Options {
		if !strings.Contains(opt.Text, "## Consequences") || !strings.Contains(opt.Text, "CREATE TABLE notes") ||
			!strings.Contains(opt.Text, "retain the final section.") || strings.Contains(opt.Text, background) {
			t.Fatalf("document structure or content lost: %q", opt.Text)
		}
	}
}

func TestRewriteRejectsIncompleteResults(t *testing.T) {
	for _, output := range []string{
		`{"options":[{"text":"unfinished`,
		`{"options":[]}`,
		`{"options":[{"text":" "}]}`,
	} {
		t.Run(output, func(t *testing.T) {
			eng, _ := newTestEngineWithWriter(t, func(_, _ string, _ int) string { return output })
			if _, err := eng.Rewrite(context.Background(), RewriteRequest{Source: "Example notes", OptionsCount: 1}); err == nil {
				t.Fatal("incomplete rewrite must not return a successful draft")
			}
		})
	}
}

func TestSyncRejectsLegacyCachedPlanBeforeWriting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "voice-profile.md")
	plan := SyncPlan{Changes: []FileChange{
		{Target: "voice-profile", Path: path, NewContent: "new profile"},
		{Target: "skill", Path: filepath.Join(t.TempDir(), "SKILL.md"), NewContent: "old instructions"},
	}}
	if written, err := ApplySync(plan); err == nil || len(written) != 0 {
		t.Fatalf("legacy plan unexpectedly applied: %v, %v", written, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("profile was written before rejecting legacy plan: %v", err)
	}
}

func TestWriterPromptIncludesUpcomingCodeBlockAndShortLeadInHint(t *testing.T) {
	req := ProposeRequest{
		Idea:            "Or build from source:",
		DocType:         "technical",
		UnitMode:        voice.UnitParagraph,
		OptionsCount:    3,
		PriorAccepted:   []string{"## Install", "```bash\n./install.sh\n```"},
		UpcomingContext: []string{"```bash\ngo install github.com/ekroon/voicetune@latest\n```", "Verify auth and voice auto-detection:"},
	}
	prompt := buildWriterUserPrompt(req, "technical", 3)
	if !strings.Contains(prompt, "Upcoming document context") {
		t.Fatalf("expected upcoming context section in prompt:\n%s", prompt)
	}
	if !strings.Contains(prompt, "go install github.com/ekroon/voicetune@latest") {
		t.Fatalf("expected upcoming code block in prompt:\n%s", prompt)
	}
	if !strings.Contains(prompt, "short lead-in") {
		t.Fatalf("expected short lead-in structural note in prompt:\n%s", prompt)
	}

	normalReq := ProposeRequest{
		Idea:            "This paragraph explains how the caching layer avoids duplicate network requests across parallel workers while keeping invalidation predictable when settings change.",
		DocType:         "technical",
		UnitMode:        voice.UnitParagraph,
		UpcomingContext: []string{"Next prose paragraph."},
	}
	normalPrompt := buildWriterUserPrompt(normalReq, "technical", 3)
	if strings.Contains(normalPrompt, "short lead-in") {
		t.Fatalf("did not expect short lead-in note for normal paragraph:\n%s", normalPrompt)
	}

	qs := buildDecisionQuestions(voice.Profile{Name: "demo"}, "technical", []voice.Rule{{Text: "Link public repos when referencing examples"}}, nil)
	var foundRuleQ bool
	for _, q := range qs {
		if q.Name == "follows_learned_rules" {
			foundRuleQ = true
			if !strings.Contains(q.Instructions, "applicable") {
				t.Fatalf("expected follows_learned_rules to scope to applicable rules, got: %s", q.Instructions)
			}
		}
	}
	if !foundRuleQ {
		t.Fatalf("expected follows_learned_rules question")
	}
}
