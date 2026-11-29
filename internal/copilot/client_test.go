package copilot

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type staticProvider struct {
	creds Credentials
}

func TestClientRejectsTruncatedOutput(t *testing.T) {
	tests := []struct {
		name, endpoint, response string
	}{
		{"chat length", "/chat/completions", `{"choices":[{"finish_reason":"length","message":{"content":"partial text"}}]}`},
		{"chat filter", "/chat/completions", `{"choices":[{"finish_reason":"content_filter","message":{"content":"partial text"}}]}`},
		{"responses incomplete", "/responses", `{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output_text":"partial text"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/models" {
					_ = json.NewEncoder(w).Encode(map[string]any{"data": []ModelInfo{{ID: "writer", SupportedEndpoints: []string{tt.endpoint}}}})
					return
				}
				_, _ = w.Write([]byte(tt.response))
			}))
			defer srv.Close()
			client := &Client{Provider: staticProvider{creds: Credentials{Token: "test", BaseURL: srv.URL}}, HTTPClient: srv.Client()}
			out, err := client.Complete(context.Background(), CompleteRequest{Model: "writer", Prompt: "Example notes"})
			if out != "" || err == nil || !strings.Contains(err.Error(), "incomplete") {
				t.Fatalf("truncated output treated as success: %q, %v", out, err)
			}
		})
	}
}

func (s staticProvider) Credentials(context.Context) (Credentials, error) {
	return s.creds, nil
}

func TestClientModelRoutingDecisionsAndEmbeddings(t *testing.T) {
	var hitChat, hitResponses, hitDecisions, hitEmbeddings int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []ModelInfo{
					{ID: "claude-sonnet-5.5", SupportedEndpoints: []string{"/chat/completions"}, ModelPickerEnabled: true},
					{ID: "gpt-5.6-luna", SupportedEndpoints: []string{"/responses"}, ModelPickerEnabled: true},
					{ID: "gpt-6-luna-decisions", SupportedEndpoints: []string{"/v1/decisions"}},
					{ID: "text-embedding-3-small"},
				},
			})
		case "/chat/completions":
			hitChat++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{
					{"message": map[string]any{"content": "chat-ok"}},
				},
			})
		case "/responses":
			hitResponses++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"output_text": "responses-ok",
			})
		case "/v1/decisions":
			hitDecisions++
			if r.Header.Get("X-Interaction-Type") != "conversation-decision" {
				t.Errorf("missing X-Interaction-Type header")
			}
			_ = json.NewEncoder(w).Encode(DecisionResponse{
				Model: "gpt-6-luna",
				Answers: []DecisionAnswer{
					{Type: "predicate", Name: "clean", Probability: 0.91},
					{Type: "score", Name: "voice", Score: 0.82},
				},
			})
		case "/embeddings":
			hitEmbeddings++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{"index": 1, "embedding": []float64{0, 1}},
					{"index": 0, "embedding": []float64{1, 0}},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := &Client{
		Provider: staticProvider{creds: Credentials{
			Token:   "test-tok",
			BaseURL: srv.URL,
		}},
		HTTPClient: srv.Client(),
	}

	ctx := context.Background()
	writer, err := client.PickWriterModel(ctx, "")
	if err != nil || writer != "claude-sonnet-5.5" {
		t.Fatalf("PickWriterModel = (%q, %v), want claude-sonnet-5.5", writer, err)
	}
	if fast := client.PickFastModel(ctx, writer); fast != "gpt-5.6-luna" {
		t.Fatalf("PickFastModel = %q, want gpt-5.6-luna", fast)
	}
	if dec := client.DecisionModel(ctx); dec != "gpt-6-luna-decisions" {
		t.Fatalf("DecisionModel = %q, want gpt-6-luna-decisions", dec)
	}

	outChat, err := client.Complete(ctx, CompleteRequest{Model: "claude-sonnet-5.5", Prompt: "hi"})
	if err != nil || outChat != "chat-ok" {
		t.Fatalf("Complete(chat) = (%q, %v)", outChat, err)
	}
	outResp, err := client.Complete(ctx, CompleteRequest{Model: "gpt-5.6-luna", Prompt: "hi"})
	if err != nil || outResp != "responses-ok" {
		t.Fatalf("Complete(responses) = (%q, %v)", outResp, err)
	}

	decResp, err := client.Decide(ctx, "", "some text", []DecisionQuestion{
		{Type: "predicate", Name: "clean", Instructions: "Clean?"},
	})
	if err != nil {
		t.Fatalf("Decide err: %v", err)
	}
	if ans, ok := decResp.AnswerByName("clean"); !ok || ans.Probability != 0.91 {
		t.Fatalf("unexpected decision answer: %+v", decResp)
	}

	vecs, err := client.Embed(ctx, []string{"a", "b"})
	if err != nil || len(vecs) != 2 || vecs[0][0] != 1 || vecs[1][1] != 1 {
		t.Fatalf("Embed = (%v, %v)", vecs, err)
	}

	if hitChat != 1 || hitResponses != 1 || hitDecisions != 1 || hitEmbeddings != 1 {
		t.Fatalf("unexpected hit counts: chat=%d resp=%d dec=%d emb=%d", hitChat, hitResponses, hitDecisions, hitEmbeddings)
	}
}

func TestDefaultTokenProviderAppsJSONExchange(t *testing.T) {
	capiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer capiSrv.Close()

	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/copilot_internal/v2/token" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "token ghu_test_oauth" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":      "exchanged_capi_token",
			"expires_at": 4102444800,
			"endpoints":  map[string]string{"api": capiSrv.URL},
		})
	}))
	defer ghSrv.Close()

	cfgDir := t.TempDir()
	appsJSON := `{"github.com:app":{"oauth_token":"ghu_test_oauth"}}`
	if err := os.WriteFile(filepath.Join(cfgDir, "apps.json"), []byte(appsJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("VOICETUNE_TOKEN", "")
	t.Setenv("COPILOT_TOKEN", "")
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("COPILOT_API_URL", "")

	prov := &DefaultTokenProvider{
		HTTPClient:   ghSrv.Client(),
		GitHubAPIURL: ghSrv.URL,
		ConfigDir:    cfgDir,
		SkipGHCLI:    true,
	}
	creds, err := prov.Credentials(context.Background())
	if err != nil {
		t.Fatalf("Credentials error: %v", err)
	}
	if creds.Token != "exchanged_capi_token" || creds.BaseURL != capiSrv.URL || creds.Mode != AuthModeExchange {
		t.Fatalf("unexpected creds: %+v", creds)
	}
}
