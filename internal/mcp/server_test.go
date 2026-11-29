package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ekroon/voicetune/internal/copilot"
	"github.com/ekroon/voicetune/internal/engine"
	"github.com/ekroon/voicetune/internal/selfupdate"
	"github.com/ekroon/voicetune/internal/voice"
)

type stubProvider struct{ url string }

func (s stubProvider) Credentials(context.Context) (copilot.Credentials, error) {
	return copilot.Credentials{Token: "tok", BaseURL: s.url}, nil
}

func newTestMCPServer(t *testing.T) *Server {
	t.Helper()
	prof, err := voice.InitVoiceDir(filepath.Join(t.TempDir(), "v"), "mcptest")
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
					{ID: "gpt-6-luna-decisions", SupportedEndpoints: []string{"/v1/decisions"}},
				},
			})
		case "/chat/completions":
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			raw, _ := json.Marshal(req)
			if strings.Contains(string(raw), "reusable writing-style preferences") {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"choices": []map[string]any{{"message": map[string]any{"content": `{"rules":[{"rule":"Prefer short punchy openings","doc_type":"all"}],"avoid_phrases":[]}`}}},
				})
				return
			}
			if strings.Contains(string(raw), "Existing file content:") {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"choices": []map[string]any{{"message": map[string]any{"content": `{"changed":true,"reason":"Added learned rule","content":"# mcptest Voice Profile\n\n- Prefer short punchy openings.\n"}`}}},
				})
				return
			}
			if strings.Contains(string(raw), "ENTIRE source document") {
				document := "# Example storage\n\n## Context\n\nThe app stores notes locally.\n\n## Decision\n\nUse SQLite.\n\n```sql\nCREATE TABLE notes (id INTEGER PRIMARY KEY);\n```\n\n## Consequences\n\nKeep migrations explicit."
				options, _ := json.Marshal(map[string]any{"options": []engine.Candidate{
					{Angle: "direct", Text: document},
					{Angle: "tight", Text: strings.Replace(document, "The app stores notes locally.", "Notes stay local.", 1)},
				}})
				_ = json.NewEncoder(w).Encode(map[string]any{
					"choices": []map[string]any{{"finish_reason": "stop", "message": map[string]any{"content": string(options)}}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{"message": map[string]any{"content": `{"options":[{"angle":"direct","text":"Flip the flag for five minutes and watch what happens."},{"angle":"casual","text":"Maybe we just toggle the flag for 5 mins first."}]}`}}},
			})
		case "/v1/decisions":
			_ = json.NewEncoder(w).Encode(copilot.DecisionResponse{
				Model: "gpt-6-luna",
				Answers: []copilot.DecisionAnswer{
					{Type: "score", Name: "human_naturalness", Score: 0.9},
					{Type: "score", Name: "voice_match", Score: 0.88},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	client := &copilot.Client{Provider: stubProvider{url: srv.URL}, HTTPClient: srv.Client()}
	mcpSrv := NewServer(engine.New(client, prof, store, ""), "test")
	mcpSrv.StateDir = filepath.Join(t.TempDir(), "mcp-state")
	return mcpSrv
}

func TestMCPNewlineSessionWorkflow(t *testing.T) {
	srv := newTestMCPServer(t)

	// 1. Initialize + tools/list + start session.
	var in bytes.Buffer
	in.WriteString(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}` + "\n")
	in.WriteString(`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n")
	in.WriteString(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}` + "\n")
	in.WriteString(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"voice_start_session","arguments":{"text":"First paragraph idea.\n\nSecond paragraph idea.","unit":"paragraph","options_count":2}}}` + "\n")
	in.WriteString(`{"jsonrpc":"2.0","id":4,"method":"resources/read","params":{"uri":"voicetune://profile"}}` + "\n")

	var out bytes.Buffer
	if err := srv.Serve(context.Background(), &in, &out); err != nil {
		t.Fatalf("Serve error: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 responses, got %d:\n%s", len(lines), out.String())
	}

	var startResp struct {
		Result struct {
			StructuredContent struct {
				SessionID  string `json:"session_id"`
				TotalUnits int    `json:"total_units"`
				Options    []any  `json:"options"`
			} `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[2]), &startResp); err != nil {
		t.Fatalf("decode startResp: %v", err)
	}
	sid := startResp.Result.StructuredContent.SessionID
	if sid == "" || startResp.Result.StructuredContent.TotalUnits != 2 || len(startResp.Result.StructuredContent.Options) != 2 {
		t.Fatalf("unexpected start session result: %s", lines[2])
	}

	// 2. Drive feedback: revise unit 1 -> accept unit 1 -> accept unit 2 -> done.
	var in2 bytes.Buffer
	fmt.Fprintf(&in2, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"voice_feedback","arguments":{"session_id":%q,"action":"revise","feedback":"make it punchier"}}}`+"\n", sid)
	fmt.Fprintf(&in2, `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"voice_feedback","arguments":{"session_id":%q,"action":"accept","selected_option":1}}}`+"\n", sid)
	fmt.Fprintf(&in2, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"voice_feedback","arguments":{"session_id":%q,"action":"accept","selected_option":1}}}`+"\n", sid)

	var out2 bytes.Buffer
	if err := srv.Serve(context.Background(), &in2, &out2); err != nil {
		t.Fatalf("Serve round 2 error: %v", err)
	}
	lines2 := strings.Split(strings.TrimSpace(out2.String()), "\n")
	if len(lines2) != 3 {
		t.Fatalf("expected 3 responses, got %d", len(lines2))
	}
	if !strings.Contains(lines2[2], `"done":true`) {
		t.Fatalf("expected session completion on unit 2 accept, got: %s", lines2[2])
	}
	if len(srv.Engine.Store.Snapshot().Rules) == 0 {
		t.Fatalf("expected learned rule persisted from revise feedback")
	}
}

func TestMCPContentLengthFraming(t *testing.T) {
	srv := newTestMCPServer(t)
	reqBody := `{"jsonrpc":"2.0","id":9,"method":"ping"}`
	// Put Content-Type BEFORE Content-Length to verify header-order independence.
	framed := fmt.Sprintf("Content-Type: application/vscode-jsonrpc; charset=utf-8\r\nContent-Length: %d\r\n\r\n%s", len(reqBody), reqBody)

	var out bytes.Buffer
	if err := srv.Serve(context.Background(), strings.NewReader(framed), &out); err != nil {
		t.Fatalf("Serve framed error: %v", err)
	}
	if !strings.HasPrefix(out.String(), "Content-Length:") || !strings.Contains(out.String(), `"id":9`) {
		t.Fatalf("unexpected framed response: %q", out.String())
	}
}

func TestMCPSyncPlanCacheAndProfileReload(t *testing.T) {
	srv := newTestMCPServer(t)

	// Add a raw rule and phrase, remove phrase, then preview and apply sync via plan_id.
	var in bytes.Buffer
	in.WriteString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"voice_rules","arguments":{"action":"add","raw":true,"text":"Prefer short punchy openings","doc_type":"all"}}}` + "\n")
	in.WriteString(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"voice_sync_profile","arguments":{"apply":false}}}` + "\n")

	var out bytes.Buffer
	if err := srv.Serve(context.Background(), &in, &out); err != nil {
		t.Fatalf("Serve preview error: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 responses, got %d", len(lines))
	}
	if strings.Contains(lines[1], `"new_content"`) {
		t.Fatalf("expected lean sync preview without new_content bloat: %s", lines[1])
	}

	var previewResp struct {
		Result struct {
			StructuredContent struct {
				PlanID string `json:"plan_id"`
			} `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[1]), &previewResp); err != nil {
		t.Fatalf("decode preview: %v", err)
	}
	pid := previewResp.Result.StructuredContent.PlanID
	if pid == "" {
		t.Fatalf("expected non-empty plan_id: %s", lines[1])
	}

	// Apply cached plan_id and verify voicetune://profile reflects the updated content immediately.
	var in2 bytes.Buffer
	fmt.Fprintf(&in2, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"voice_sync_profile","arguments":{"apply":true,"plan_id":%q}}}`+"\n", pid)
	in2.WriteString(`{"jsonrpc":"2.0","id":4,"method":"resources/read","params":{"uri":"voicetune://profile"}}` + "\n")

	var out2 bytes.Buffer
	if err := srv.Serve(context.Background(), &in2, &out2); err != nil {
		t.Fatalf("Serve apply error: %v", err)
	}
	lines2 := strings.Split(strings.TrimSpace(out2.String()), "\n")
	if !strings.Contains(lines2[0], `"applied":true`) {
		t.Fatalf("expected applied=true, got: %s", lines2[0])
	}
	if !strings.Contains(lines2[1], "Prefer short punchy openings") {
		t.Fatalf("expected voicetune://profile to be reloaded after sync apply, got: %s", lines2[1])
	}
}

func TestMCPRichRewriteAndToolDefinitions(t *testing.T) {
	srv := newTestMCPServer(t)
	raw := json.RawMessage(`{
		"source":"# Example storage\n\n## Context\n\nThe app stores notes locally.\n\n## Decision\n\nUse SQLite.\n\n\u0060\u0060\u0060sql\nCREATE TABLE notes (id INTEGER PRIMARY KEY);\n\u0060\u0060\u0060\n\n## Consequences\n\nKeep migrations explicit.",
		"doc_type":"adr",
		"purpose":"record the durable decision",
		"audience":"engineers",
		"background_context":"The migration has two stages.",
		"preserve":["SQLite remains the local store"],
		"constraints":["Use plain language"],
		"length":"one paragraph",
		"format":"prose",
		"options_count":2
	}`)
	result, err := srv.callTool(context.Background(), "voice_rewrite", raw)
	if err != nil {
		t.Fatalf("voice_rewrite error: %v", err)
	}
	rewrite, ok := result.(engine.ProposeResult)
	if !ok {
		t.Fatalf("expected ProposeResult, got %T", result)
	}
	if rewrite.DocType != "adr" || len(rewrite.Options) != 2 {
		t.Fatalf("unexpected rewrite result: %+v", rewrite)
	}
	for _, option := range rewrite.Options {
		if !strings.Contains(option.Text, "## Context") || !strings.Contains(option.Text, "CREATE TABLE notes") ||
			!strings.HasSuffix(option.Text, "Keep migrations explicit.") {
			t.Fatalf("MCP failed to return the complete document: %q", option.Text)
		}
	}

	names := make(map[string]bool)
	for _, tool := range toolDefinitions() {
		names[tool["name"].(string)] = true
	}
	if !names["voice_rewrite"] || !names["voice_sync_profile"] || names["voice_sync_skill"] {
		t.Fatalf("unexpected MCP tool names: %+v", names)
	}
}

func TestMCPFeedbackAcceptWithNoteBackAndStatus(t *testing.T) {
	srv := newTestMCPServer(t)

	var in bytes.Buffer
	in.WriteString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"voice_start_session","arguments":{"text":"One. Two.\n\nThree.","unit":"paragraph","options_count":2}}}` + "\n")
	var out bytes.Buffer
	if err := srv.Serve(context.Background(), &in, &out); err != nil {
		t.Fatal(err)
	}
	var startResp struct {
		Result struct {
			StructuredContent struct {
				SessionID string `json:"session_id"`
			} `json:"structuredContent"`
		} `json:"result"`
	}
	_ = json.Unmarshal([]byte(strings.TrimSpace(out.String())), &startResp)
	sid := startResp.Result.StructuredContent.SessionID

	// Accept unit 1 WITH feedback, check status, then go back to unit 1, then switch unit mode to line.
	var in2 bytes.Buffer
	fmt.Fprintf(&in2, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"voice_feedback","arguments":{"session_id":%q,"action":"accept","selected_option":1,"feedback":"keep openings punchy"}}}`+"\n", sid)
	fmt.Fprintf(&in2, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"voice_feedback","arguments":{"session_id":%q,"action":"status"}}}`+"\n", sid)
	fmt.Fprintf(&in2, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"voice_feedback","arguments":{"session_id":%q,"action":"back","unit":"line"}}}`+"\n", sid)
	in2.WriteString(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"voice_status","arguments":{"check_api":false}}}` + "\n")

	var out2 bytes.Buffer
	if err := srv.Serve(context.Background(), &in2, &out2); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out2.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 responses, got %d", len(lines))
	}
	if len(srv.Engine.Store.Snapshot().Rules) == 0 {
		t.Fatalf("expected feedback accompanying action=accept to persist a learned rule")
	}
	if !strings.Contains(lines[1], `"unit_index":2`) {
		t.Fatalf("expected status to report unit_index 2, got: %s", lines[1])
	}
	if !strings.Contains(lines[2], `"unit_index":1`) || !strings.Contains(lines[2], `"unit_mode":"line"`) {
		t.Fatalf("expected back+unit=line to revisit unit 1 in line mode, got: %s", lines[2])
	}
	if strings.Contains(lines[3], `"copilot_auth"`) {
		t.Fatalf("expected check_api=false to skip copilot_auth network probe, got: %s", lines[3])
	}
}

func TestMCPInitializeInstructionsAndStandaloneChoiceFeedback(t *testing.T) {
	srv := newTestMCPServer(t)

	var in bytes.Buffer
	in.WriteString(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}` + "\n")
	in.WriteString(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"voice_feedback","arguments":{"action":"accept","proposed_text":"Flip the flag for five minutes.","rejected_texts":["We should leverage a phased feature flag rollout."],"doc_type":"slack"}}}` + "\n")
	in.WriteString(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"voice_feedback","arguments":{"action":"accept","proposed_text":"Ship it now.","doc_type":"slack"}}}` + "\n")

	var out bytes.Buffer
	if err := srv.Serve(context.Background(), &in, &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 responses, got %d", len(lines))
	}
	if !strings.Contains(lines[0], `"instructions"`) || !strings.Contains(lines[0], "voice_feedback") {
		t.Fatalf("expected initialize instructions mentioning voice_feedback, got: %s", lines[0])
	}
	if strings.Contains(lines[1], `"isError":true`) {
		t.Fatalf("expected standalone choice feedback to succeed, got: %s", lines[1])
	}
	if !strings.Contains(lines[1], "Learned:") {
		t.Fatalf("expected text summary to report learned rules, got: %s", lines[1])
	}
	if strings.Contains(lines[2], `"isError":true`) {
		t.Fatalf("expected standalone accept without rejected_texts to succeed, got: %s", lines[2])
	}
	if srv.Engine.Store.Stats().TotalUnits < 2 {
		t.Fatalf("expected standalone accept events to be recorded in stats, got: %+v", srv.Engine.Store.Stats())
	}

	// Verify session skips Markdown headings verbatim and pauses learning on high-divergence custom phrasing without a reason.
	var in3 bytes.Buffer
	in3.WriteString(`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"voice_start_session","arguments":{"text":"# My Title\n\nTest paragraph.\n\nSecond paragraph.","unit":"paragraph","options_count":2}}}` + "\n")
	var out3 bytes.Buffer
	if err := srv.Serve(context.Background(), &in3, &out3); err != nil {
		t.Fatal(err)
	}
	var startResp struct {
		Result struct {
			StructuredContent struct {
				SessionID  string `json:"session_id"`
				UnitIndex  int    `json:"unit_index"`
				SourceIdea string `json:"source_idea"`
			} `json:"structuredContent"`
		} `json:"result"`
	}
	_ = json.Unmarshal([]byte(strings.TrimSpace(out3.String())), &startResp)
	if startResp.Result.StructuredContent.UnitIndex != 2 || startResp.Result.StructuredContent.SourceIdea != "Test paragraph." {
		t.Fatalf("expected heading unit 1 to be skipped verbatim, got: %s", out3.String())
	}

	rulesBefore := len(srv.Engine.Store.Snapshot().Rules)
	pairsBefore := len(srv.Engine.Store.Snapshot().GoldenPairs)

	// 1) High-divergence custom phrasing WITHOUT feedback -> accepted, asks clarification, writes nothing yet.
	var in4 bytes.Buffer
	fmt.Fprintf(&in4, `{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"voice_feedback","arguments":{"session_id":%q,"action":"custom","custom_text":"My own phrasing instead."}}}`+"\n", startResp.Result.StructuredContent.SessionID)
	var out4 bytes.Buffer
	if err := srv.Serve(context.Background(), &in4, &out4); err != nil {
		t.Fatal(err)
	}
	got4 := out4.String()
	if !strings.Contains(got4, "Clarification needed") || !strings.Contains(got4, `"pending_edit_id"`) {
		t.Fatalf("expected high-divergence custom phrasing without reason to request clarification, got: %s", got4)
	}
	if len(srv.Engine.Store.Snapshot().Rules) != rulesBefore || len(srv.Engine.Store.Snapshot().GoldenPairs) != pairsBefore {
		t.Fatalf("expected no rules/pairs saved before clarification")
	}

	var clarifyPromptResp struct {
		Result struct {
			StructuredContent struct {
				PendingEditID string `json:"pending_edit_id"`
			} `json:"structuredContent"`
		} `json:"result"`
	}
	_ = json.Unmarshal([]byte(strings.TrimSpace(got4)), &clarifyPromptResp)
	peID := clarifyPromptResp.Result.StructuredContent.PendingEditID

	// 2) Resolve pending clarification as content-only (learn_mode=skip) -> still nothing saved.
	var in5 bytes.Buffer
	fmt.Fprintf(&in5, `{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"voice_feedback","arguments":{"action":"clarify","pending_edit_id":%q,"learn_mode":"skip"}}}`+"\n", peID)
	// 3) Unit 3: 1-step custom phrasing WITH feedback -> learns immediately and preserves heading in final_text.
	fmt.Fprintf(&in5, `{"jsonrpc":"2.0","id":13,"method":"tools/call","params":{"name":"voice_feedback","arguments":{"session_id":%q,"action":"custom","custom_text":"Short closing line.","feedback":"keep endings concise"}}}`+"\n", startResp.Result.StructuredContent.SessionID)
	var out5 bytes.Buffer
	if err := srv.Serve(context.Background(), &in5, &out5); err != nil {
		t.Fatal(err)
	}
	lines5 := strings.Split(strings.TrimSpace(out5.String()), "\n")
	if len(lines5) != 2 {
		t.Fatalf("expected 2 responses, got %d:\n%s", len(lines5), out5.String())
	}
	if !strings.Contains(lines5[0], "Learning skipped") {
		t.Fatalf("expected clarify learn_mode=skip confirmation, got: %s", lines5[0])
	}
	if !strings.Contains(lines5[1], "# My Title") || !strings.Contains(lines5[1], "My own phrasing instead.") || !strings.Contains(lines5[1], "Short closing line.") || !strings.Contains(lines5[1], "Learned:") {
		t.Fatalf("expected 1-step custom+feedback to learn and keep heading in final_text, got: %s", lines5[1])
	}
	if len(srv.Engine.Store.Snapshot().GoldenPairs) != pairsBefore+1 {
		t.Fatalf("expected exactly 1 golden pair from 1-step explained custom phrasing, got %d (before=%d)", len(srv.Engine.Store.Snapshot().GoldenPairs), pairsBefore)
	}
}

func TestMCPSessionPassesUpcomingCodeBlockContext(t *testing.T) {
	prof, err := voice.InitVoiceDir(filepath.Join(t.TempDir(), "v"), "mcptest")
	if err != nil {
		t.Fatal(err)
	}
	store, err := voice.OpenStoreAt(t.TempDir(), prof.ID, prof.Name)
	if err != nil {
		t.Fatal(err)
	}

	var capturedPrompt string
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []copilot.ModelInfo{
					{ID: "claude-sonnet-5.5", SupportedEndpoints: []string{"/chat/completions"}, ModelPickerEnabled: true},
					{ID: "gpt-6-luna-decisions", SupportedEndpoints: []string{"/v1/decisions"}},
				},
			})
		case "/chat/completions":
			var req struct {
				Messages []struct {
					Role    string `json:"role"`
					Content string `json:"content"`
				} `json:"messages"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			for _, m := range req.Messages {
				if m.Role == "user" {
					capturedPrompt = m.Content
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{"message": map[string]any{"content": `{"options":[{"angle":"direct","text":"Or install from source with Go:"}]}`}}},
			})
		case "/v1/decisions":
			_ = json.NewEncoder(w).Encode(copilot.DecisionResponse{
				Model:   "gpt-6-luna",
				Answers: []copilot.DecisionAnswer{{Type: "score", Name: "human_naturalness", Score: 0.9}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(httpSrv.Close)

	client := &copilot.Client{Provider: stubProvider{url: httpSrv.URL}, HTTPClient: httpSrv.Client()}
	srv := NewServer(engine.New(client, prof, store, ""), "test")

	var in bytes.Buffer
	in.WriteString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"voice_start_session","arguments":{"text":"## Install\n\nOr build from source:\n\n` + "```bash\\ngo install github.com/ekroon/voicetune@latest\\n```" + `","unit":"paragraph","options_count":1}}}` + "\n")
	var out bytes.Buffer
	if err := srv.Serve(context.Background(), &in, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(capturedPrompt, "go install github.com/ekroon/voicetune@latest") {
		t.Fatalf("expected MCP session writer prompt to include upcoming code block, got:\n%s", capturedPrompt)
	}
	if !strings.Contains(capturedPrompt, "short lead-in") {
		t.Fatalf("expected MCP session writer prompt to include short lead-in note, got:\n%s", capturedPrompt)
	}
}

func TestMCPStatusVersionAndUpdateCheck(t *testing.T) {
	srv := newTestMCPServer(t)
	srv.Version = "v0.1.2"
	binPath := filepath.Join(t.TempDir(), "fake-voicetune")
	if err := os.WriteFile(binPath, []byte("v0.1.2-bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	srv.BinaryID = selfupdate.BinaryIdentity{
		Path:           binPath,
		SHA256:         "different-hash-from-disk",
		RunningVersion: "v0.1.2",
	}
	srv.latestReleaseFn = func(context.Context, string) (selfupdate.ReleaseInfo, error) {
		return selfupdate.ReleaseInfo{
			TagName: "v0.1.3",
			HTMLURL: "https://github.com/ekroon/voicetune/releases/tag/v0.1.3",
		}, nil
	}

	var in bytes.Buffer
	in.WriteString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"voice_status","arguments":{"check_api":false,"check_update":true}}}` + "\n")
	var out bytes.Buffer
	if err := srv.Serve(context.Background(), &in, &out); err != nil {
		t.Fatal(err)
	}

	var resp struct {
		Result struct {
			StructuredContent struct {
				RunningVersion  string `json:"running_version"`
				BinaryChanged   bool   `json:"binary_changed"`
				RestartNeeded   bool   `json:"restart_needed"`
				LatestRelease   string `json:"latest_release"`
				UpdateAvailable bool   `json:"update_available"`
			} `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &resp); err != nil {
		t.Fatalf("unmarshal: %v (%s)", err, out.String())
	}
	sc := resp.Result.StructuredContent
	if sc.RunningVersion != "v0.1.2" || !sc.BinaryChanged || !sc.RestartNeeded || sc.LatestRelease != "v0.1.3" || !sc.UpdateAvailable {
		t.Fatalf("unexpected voice_status version fields: %+v", sc)
	}
}

func TestMCPReloadHandoffPreservesSession(t *testing.T) {
	srv := newTestMCPServer(t)
	srv.Version = "v0.1.2"
	binPath := filepath.Join(t.TempDir(), "fake-voicetune")
	if err := os.WriteFile(binPath, []byte("new-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	srv.BinaryID = selfupdate.BinaryIdentity{
		Path:           binPath,
		SHA256:         "old-hash",
		RunningVersion: "v0.1.2",
	}

	var capturedHandoff string
	var capturedPath string
	var capturedArgs []string
	srv.canReexecFn = func() bool { return true }
	srv.reexecFn = func(p string, args []string, extraEnv []string) error {
		capturedPath = p
		capturedArgs = args
		for _, kv := range extraEnv {
			if strings.HasPrefix(kv, handoffEnvVar+"=") {
				capturedHandoff = strings.TrimPrefix(kv, handoffEnvVar+"=")
			}
		}
		return nil
	}

	var in bytes.Buffer
	in.WriteString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"voice_start_session","arguments":{"text":"First paragraph.\n\nSecond paragraph.","unit":"paragraph","options_count":2}}}` + "\n")
	in.WriteString(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"voice_reload","arguments":{}}}` + "\n")
	var out bytes.Buffer
	if err := srv.Serve(context.Background(), &in, &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 responses before reexec, got %d: %s", len(lines), out.String())
	}
	var startResp struct {
		Result struct {
			StructuredContent struct {
				SessionID string `json:"session_id"`
			} `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &startResp); err != nil {
		t.Fatal(err)
	}
	sid := startResp.Result.StructuredContent.SessionID
	if capturedPath != binPath || len(capturedArgs) == 0 || capturedHandoff == "" {
		t.Fatalf("expected reexec with handoff file, got path=%q args=%v handoff=%q", capturedPath, capturedArgs, capturedHandoff)
	}

	// Simulate the newly exec'd process starting with VOICETUNE_MCP_HANDOFF.
	t.Setenv(handoffEnvVar, capturedHandoff)
	srv2 := newTestMCPServer(t)
	srv2.Version = "v0.1.3"
	var in2 bytes.Buffer
	fmt.Fprintf(&in2, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"voice_feedback","arguments":{"session_id":%q,"action":"status"}}}`+"\n", sid)
	var out2 bytes.Buffer
	if err := srv2.Serve(context.Background(), &in2, &out2); err != nil {
		t.Fatal(err)
	}
	lines2 := strings.Split(strings.TrimSpace(out2.String()), "\n")
	if len(lines2) != 2 {
		t.Fatalf("expected tools/list_changed notification + status response, got %d:\n%s", len(lines2), out2.String())
	}
	if !strings.Contains(lines2[0], "notifications/tools/list_changed") {
		t.Fatalf("expected notifications/tools/list_changed, got: %s", lines2[0])
	}
	if !strings.Contains(lines2[1], sid) {
		t.Fatalf("expected restored session %s in response, got: %s", sid, lines2[1])
	}
	if _, err := os.Stat(capturedHandoff); !os.IsNotExist(err) {
		t.Fatalf("expected handoff file to be removed after restore")
	}
}

func TestMCPRealSubprocessHotSwap(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("execve hot-swap is Unix-only")
	}
	tmp := t.TempDir()
	voiceDir := filepath.Join(tmp, "voice")
	if _, err := voice.InitVoiceDir(voiceDir, "hotswap"); err != nil {
		t.Fatal(err)
	}

	binLive := filepath.Join(tmp, "voicetune")
	binV2 := filepath.Join(tmp, "voicetune-v2")
	repoRoot := filepath.Join("..", "..")

	build := func(outPath, ver string) {
		cmd := exec.Command("go", "build", "-ldflags", "-X main.version="+ver, "-o", outPath, ".")
		cmd.Dir = repoRoot
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go build %s failed: %v\n%s", ver, err, string(out))
		}
	}
	build(binLive, "v0.1.0")
	build(binV2, "v0.2.0")

	cmd := exec.Command(binLive, "mcp", "--voice", voiceDir)
	cmd.Env = append(os.Environ(), "VOICETUNE_CONFIG_DIR="+filepath.Join(tmp, "cfg"))
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	origPID := cmd.Process.Pid
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	})

	rd := bufio.NewReader(stdout)
	send := func(msg string) string {
		t.Helper()
		if _, err := stdin.Write([]byte(msg + "\n")); err != nil {
			t.Fatalf("write stdin: %v (stderr: %s)", err, stderr.String())
		}
		line, err := rd.ReadString('\n')
		if err != nil {
			t.Fatalf("read stdout: %v (stderr: %s)", err, stderr.String())
		}
		return strings.TrimSpace(line)
	}

	// 1. Confirm running v0.1.0.
	resp1 := send(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"voice_status","arguments":{"check_api":false,"check_update":false}}}`)
	if !strings.Contains(resp1, `"running_version":"v0.1.0"`) || !strings.Contains(resp1, `"binary_changed":false`) {
		t.Fatalf("unexpected initial status: %s", resp1)
	}

	// 2. Atomically replace binary on disk with v0.2.0.
	if err := os.Rename(binV2, binLive); err != nil {
		t.Fatal(err)
	}

	// 3. voice_status detects binary_changed + binary_version=v0.2.0.
	resp2 := send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"voice_status","arguments":{"check_api":false,"check_update":false}}}`)
	if !strings.Contains(resp2, `"binary_changed":true`) || !strings.Contains(resp2, `"binary_version":"v0.2.0"`) {
		t.Fatalf("expected binary_changed=true and v0.2.0, got: %s", resp2)
	}

	// 4. voice_reload swaps process in-place and emits notifications/tools/list_changed.
	resp3 := send(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"voice_reload","arguments":{}}}`)
	if !strings.Contains(resp3, `"reloaded":true`) || !strings.Contains(resp3, `"target_version":"v0.2.0"`) {
		t.Fatalf("expected reloaded=true to v0.2.0, got: %s", resp3)
	}
	notif, err := rd.ReadString('\n')
	if err != nil {
		t.Fatalf("read tools/list_changed after execve: %v (stderr: %s)", err, stderr.String())
	}
	if !strings.Contains(notif, "notifications/tools/list_changed") {
		t.Fatalf("expected notifications/tools/list_changed after reload, got: %s", notif)
	}

	// 5. Same pipe + same PID is now running v0.2.0!
	resp4 := send(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"voice_status","arguments":{"check_api":false,"check_update":false}}}`)
	if !strings.Contains(resp4, `"running_version":"v0.2.0"`) || !strings.Contains(resp4, `"binary_changed":false`) {
		t.Fatalf("expected running_version=v0.2.0 after hot-swap, got: %s", resp4)
	}
	if cmd.Process.Pid != origPID {
		t.Fatalf("expected same PID %d after execve, got %d", origPID, cmd.Process.Pid)
	}
}

func TestMCPSessionPersistsAcrossRestart(t *testing.T) {
	sharedStateDir := filepath.Join(t.TempDir(), "mcp-state")

	srv1 := newTestMCPServer(t)
	srv1.StateDir = sharedStateDir

	var in1 bytes.Buffer
	in1.WriteString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"voice_start_session","arguments":{"text":"First paragraph idea.\n\nSecond paragraph idea.","unit":"paragraph","options_count":2}}}` + "\n")
	var out1 bytes.Buffer
	if err := srv1.Serve(context.Background(), &in1, &out1); err != nil {
		t.Fatal(err)
	}
	var startResp struct {
		Result struct {
			StructuredContent struct {
				SessionID string `json:"session_id"`
			} `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out1.Bytes()), &startResp); err != nil {
		t.Fatal(err)
	}
	sid := startResp.Result.StructuredContent.SessionID
	if sid == "" {
		t.Fatalf("expected non-empty session_id")
	}

	// Accept unit 1 on srv1 so progress advances to unit 2.
	var in1b bytes.Buffer
	fmt.Fprintf(&in1b, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"voice_feedback","arguments":{"session_id":%q,"action":"accept","selected_option":1}}}`+"\n", sid)
	var out1b bytes.Buffer
	if err := srv1.Serve(context.Background(), &in1b, &out1b); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out1b.String(), `"unit_index":2`) {
		t.Fatalf("expected unit_index 2 after accept, got: %s", out1b.String())
	}

	// Create a brand new Server instance (simulating MCP subprocess recycle/restart with NO handoff).
	srv2 := newTestMCPServer(t)
	srv2.StateDir = sharedStateDir

	var in2 bytes.Buffer
	fmt.Fprintf(&in2, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"voice_feedback","arguments":{"session_id":%q,"action":"accept","selected_option":1}}}`+"\n", sid)
	var out2 bytes.Buffer
	if err := srv2.Serve(context.Background(), &in2, &out2); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out2.String(), `"done":true`) {
		t.Fatalf("expected restarted server to resume session %s and complete on unit 2, got: %s", sid, out2.String())
	}
}
