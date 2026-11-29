package copilot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// ModelInfo describes a model returned by GET /models.
type ModelInfo struct {
	ID                  string   `json:"id"`
	Name                string   `json:"name"`
	SupportedEndpoints  []string `json:"supported_endpoints"`
	ModelPickerEnabled  bool     `json:"model_picker_enabled"`
	ModelPickerCategory string   `json:"model_picker_category"`
}

// SupportsEndpoint reports whether the model declares support for a Copilot endpoint path.
func (m ModelInfo) SupportsEndpoint(path string) bool {
	return slices.Contains(m.SupportedEndpoints, path)
}

// DecisionLevel describes one ordered level for a score question.
type DecisionLevel struct {
	Label       string `json:"label"`
	Description string `json:"description"`
}

// DecisionChoice describes one option for a choice question.
type DecisionChoice struct {
	Value       string `json:"value"`
	Description string `json:"description"`
}

// DecisionQuestion represents a question sent to POST /v1/decisions.
type DecisionQuestion struct {
	Type         string           `json:"type"` // "predicate", "score", or "choice"
	Name         string           `json:"name"`
	Instructions string           `json:"instructions"`
	Levels       []DecisionLevel  `json:"levels,omitempty"`
	Choices      []DecisionChoice `json:"choices,omitempty"`
}

// DecisionAnswer represents one parsed answer from POST /v1/decisions.
type DecisionAnswer struct {
	Type          string                 `json:"type"`
	Name          string                 `json:"name"`
	Probability   float64                `json:"probability,omitempty"`
	Score         float64                `json:"score,omitempty"`
	Confidence    float64                `json:"confidence,omitempty"`
	Probabilities []DecisionOptionWeight `json:"probabilities,omitempty"`
}

// DecisionOptionWeight holds the probability for one score level or choice option.
type DecisionOptionWeight struct {
	Value       any     `json:"value"`
	Label       string  `json:"label,omitempty"`
	Probability float64 `json:"probability"`
}

// DecisionResponse is the response returned by POST /v1/decisions.
type DecisionResponse struct {
	Model   string           `json:"model"`
	Answers []DecisionAnswer `json:"answers"`
}

// AnswerByName returns a named decision answer if present.
func (r DecisionResponse) AnswerByName(name string) (DecisionAnswer, bool) {
	for _, ans := range r.Answers {
		if ans.Name == name {
			return ans, true
		}
	}
	return DecisionAnswer{}, false
}

// CompleteRequest configures a text generation call routed automatically across
// /chat/completions and /responses.
type CompleteRequest struct {
	Model       string
	System      string
	Prompt      string
	Temperature *float64
	MaxTokens   int
	JSONMode    bool
}

// Client interacts with the GitHub Copilot API.
type Client struct {
	Provider   TokenProvider
	HTTPClient *http.Client

	mu          sync.Mutex
	models      []ModelInfo
	modelsByID  map[string]ModelInfo
	modelsReady bool
}

// NewClient constructs a Copilot API client using default authentication discovery.
func NewClient() *Client {
	return &Client{
		Provider:   NewDefaultTokenProvider(),
		HTTPClient: &http.Client{Timeout: 90 * time.Second},
	}
}

func (c *Client) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: 90 * time.Second}
}

// Credentials returns the active credentials from the configured TokenProvider.
func (c *Client) Credentials(ctx context.Context) (Credentials, error) {
	if c.Provider == nil {
		return Credentials{}, errors.New("copilot token provider not configured")
	}
	return c.Provider.Credentials(ctx)
}

// ListModels fetches and caches available Copilot models.
func (c *Client) ListModels(ctx context.Context) ([]ModelInfo, error) {
	c.mu.Lock()
	if c.modelsReady {
		out := slices.Clone(c.models)
		c.mu.Unlock()
		return out, nil
	}
	c.mu.Unlock()

	creds, err := c.Credentials(ctx)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, creds.BaseURL+"/models", nil)
	if err != nil {
		return nil, err
	}
	applyAuthHeaders(req, creds)

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("copilot /models HTTP %d: %s", resp.StatusCode, truncateString(string(body), 300))
	}

	var parsed struct {
		Data []ModelInfo `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decode /models: %w", err)
	}

	byID := make(map[string]ModelInfo, len(parsed.Data))
	for _, m := range parsed.Data {
		byID[m.ID] = m
	}

	c.mu.Lock()
	c.models = parsed.Data
	c.modelsByID = byID
	c.modelsReady = true
	c.mu.Unlock()

	return slices.Clone(parsed.Data), nil
}

// PickWriterModel selects the best available writing model, honoring an explicit preference when present.
func (c *Client) PickWriterModel(ctx context.Context, preferred string) (string, error) {
	models, err := c.ListModels(ctx)
	if err != nil {
		if preferred != "" {
			return preferred, nil
		}
		return "", err
	}
	if preferred != "" {
		if _, ok := c.lookupModel(preferred); ok {
			return preferred, nil
		}
		return preferred, nil
	}
	candidates := []string{
		"claude-sonnet-5.5",
		"claude-sonnet-5",
		"claude-sonnet-4.5",
		"gpt-6.1-terra",
		"gpt-5.6-sol",
		"gpt-4.1",
		"gemini-4-neon",
		"gpt-4o",
	}
	for _, id := range candidates {
		if m, ok := c.lookupModel(id); ok && canGenerateText(m) {
			return m.ID, nil
		}
	}
	for _, m := range models {
		if m.ModelPickerEnabled && canGenerateText(m) {
			return m.ID, nil
		}
	}
	for _, m := range models {
		if canGenerateText(m) {
			return m.ID, nil
		}
	}
	return "", errors.New("no text generation models available on Copilot account")
}

// PickFastModel selects a fast, low-cost model for rule extraction and fallback scoring.
func (c *Client) PickFastModel(ctx context.Context, fallback string) string {
	_, err := c.ListModels(ctx)
	if err != nil {
		return fallback
	}
	candidates := []string{
		"gpt-5.6-luna",
		"claude-haiku-5.5",
		"claude-haiku-4.5",
		"gpt-5.4-nano",
		"gpt-4o-mini",
		"gpt-4.1",
	}
	for _, id := range candidates {
		if m, ok := c.lookupModel(id); ok && canGenerateText(m) {
			return m.ID
		}
	}
	return fallback
}

// DecisionModel returns the model ID supporting /v1/decisions, or empty if unavailable.
func (c *Client) DecisionModel(ctx context.Context) string {
	models, err := c.ListModels(ctx)
	if err != nil {
		return ""
	}
	for _, m := range models {
		if m.SupportsEndpoint("/v1/decisions") {
			return m.ID
		}
	}
	return ""
}

// EmbeddingModel returns an available embeddings model ID, or empty if none is listed.
func (c *Client) EmbeddingModel(ctx context.Context) string {
	models, err := c.ListModels(ctx)
	if err != nil {
		return ""
	}
	for _, preferred := range []string{"text-embedding-3-small", "text-embedding-ada-002"} {
		for _, m := range models {
			if m.ID == preferred {
				return m.ID
			}
		}
	}
	for _, m := range models {
		if strings.Contains(m.ID, "embedding") {
			return m.ID
		}
	}
	return ""
}

func (c *Client) lookupModel(id string) (ModelInfo, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	m, ok := c.modelsByID[id]
	return m, ok
}

func canGenerateText(m ModelInfo) bool {
	if len(m.SupportedEndpoints) == 0 {
		return !strings.Contains(m.ID, "embedding") && !strings.Contains(m.ID, "image")
	}
	return m.SupportsEndpoint("/chat/completions") || m.SupportsEndpoint("/responses")
}

// Complete generates text using either /chat/completions or /responses based on the model's endpoints.
func (c *Client) Complete(ctx context.Context, req CompleteRequest) (string, error) {
	if req.Model == "" {
		m, err := c.PickWriterModel(ctx, "")
		if err != nil {
			return "", err
		}
		req.Model = m
	}

	// Ensure model catalog is loaded so endpoint routing is accurate.
	_, _ = c.ListModels(ctx)
	useResponses := false
	if m, ok := c.lookupModel(req.Model); ok {
		if m.SupportsEndpoint("/responses") && !m.SupportsEndpoint("/chat/completions") {
			useResponses = true
		}
	}

	if useResponses {
		return c.completeResponses(ctx, req)
	}
	out, err := c.completeChat(ctx, req)
	if err != nil && strings.Contains(err.Error(), "unsupported_api_for_model") {
		return c.completeResponses(ctx, req)
	}
	return out, err
}

func (c *Client) completeChat(ctx context.Context, req CompleteRequest) (string, error) {
	messages := make([]map[string]string, 0, 2)
	if strings.TrimSpace(req.System) != "" {
		messages = append(messages, map[string]string{"role": "system", "content": req.System})
	}
	messages = append(messages, map[string]string{"role": "user", "content": req.Prompt})

	payload := map[string]any{
		"model":    req.Model,
		"messages": messages,
	}
	if req.Temperature != nil {
		payload["temperature"] = *req.Temperature
	}
	if req.MaxTokens > 0 {
		payload["max_tokens"] = req.MaxTokens
	}
	if req.JSONMode {
		payload["response_format"] = map[string]string{"type": "json_object"}
	}

	body, err := c.postJSON(ctx, "/chat/completions", payload, nil)
	if err != nil && req.Temperature != nil && strings.Contains(err.Error(), "temperature") {
		delete(payload, "temperature")
		body, err = c.postJSON(ctx, "/chat/completions", payload, nil)
	}
	if err != nil {
		return "", err
	}

	var parsed struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content any `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("decode /chat/completions: %w", err)
	}
	if len(parsed.Choices) == 0 {
		return "", errors.New("copilot /chat/completions returned no choices")
	}
	if reason := parsed.Choices[0].FinishReason; reason != "" && reason != "stop" {
		return "", fmt.Errorf("copilot /chat/completions output incomplete (finish_reason=%s)", reason)
	}
	return extractMessageContent(parsed.Choices[0].Message.Content), nil
}

func (c *Client) completeResponses(ctx context.Context, req CompleteRequest) (string, error) {
	inputText := req.Prompt
	if req.JSONMode && !strings.Contains(strings.ToLower(inputText), "json") {
		inputText += "\n\nRespond with valid JSON only."
	}

	payload := map[string]any{
		"model": req.Model,
		"input": inputText,
	}
	if strings.TrimSpace(req.System) != "" {
		payload["instructions"] = req.System
	}
	if req.MaxTokens > 0 {
		// Reasoning models share max_output_tokens between reasoning and visible output.
		maxOut := req.MaxTokens
		if maxOut < 1000 {
			maxOut = 1000
		}
		payload["max_output_tokens"] = maxOut
		if req.MaxTokens <= 800 {
			payload["reasoning"] = map[string]string{"effort": "low"}
		}
	}
	if req.JSONMode {
		payload["text"] = map[string]any{
			"format": map[string]any{"type": "json_object"},
		}
	}

	body, err := c.postJSON(ctx, "/responses", payload, nil)
	if err != nil && strings.Contains(err.Error(), "reasoning") {
		delete(payload, "reasoning")
		body, err = c.postJSON(ctx, "/responses", payload, nil)
	}
	if err != nil {
		return "", err
	}

	var parsed struct {
		Status            string `json:"status"`
		IncompleteDetails struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
		OutputText string `json:"output_text"`
		Output     []struct {
			Type    string `json:"type"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("decode /responses: %w", err)
	}
	if parsed.Status != "" && parsed.Status != "completed" {
		return "", fmt.Errorf("copilot /responses output incomplete (status=%s, reason=%s)", parsed.Status, parsed.IncompleteDetails.Reason)
	}
	if strings.TrimSpace(parsed.OutputText) != "" {
		return parsed.OutputText, nil
	}
	var parts []string
	for _, item := range parsed.Output {
		for _, block := range item.Content {
			if block.Text != "" {
				parts = append(parts, block.Text)
			}
		}
	}
	if len(parts) == 0 {
		return "", errors.New("copilot /responses returned empty output")
	}
	return strings.Join(parts, "\n"), nil
}

// Decide calls POST /v1/decisions with calibrated predicate/score/choice questions.
func (c *Client) Decide(ctx context.Context, model, input string, questions []DecisionQuestion) (DecisionResponse, error) {
	if model == "" {
		model = c.DecisionModel(ctx)
	}
	if model == "" {
		return DecisionResponse{}, errors.New("no Copilot Decisions API model available")
	}
	payload := map[string]any{
		"model":     model,
		"input":     input,
		"questions": questions,
	}
	extraHeaders := map[string]string{
		"X-Initiator":        "agent",
		"X-Interaction-Type": "conversation-decision",
	}
	body, err := c.postJSON(ctx, "/v1/decisions", payload, extraHeaders)
	if err != nil {
		return DecisionResponse{}, err
	}
	var out DecisionResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return DecisionResponse{}, fmt.Errorf("decode /v1/decisions: %w", err)
	}
	return out, nil
}

// Embed computes vector embeddings via POST /embeddings.
func (c *Client) Embed(ctx context.Context, texts []string) ([][]float64, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	model := c.EmbeddingModel(ctx)
	if model == "" {
		return nil, errors.New("no Copilot embedding model available")
	}
	payload := map[string]any{
		"model": model,
		"input": texts,
	}
	body, err := c.postJSON(ctx, "/embeddings", payload, nil)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float64 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decode /embeddings: %w", err)
	}
	vectors := make([][]float64, len(texts))
	for i, item := range parsed.Data {
		idx := item.Index
		if idx < 0 || idx >= len(vectors) {
			idx = i
		}
		if idx < len(vectors) {
			vectors[idx] = item.Embedding
		}
	}
	return vectors, nil
}

func (c *Client) postJSON(ctx context.Context, path string, payload any, extraHeaders map[string]string) ([]byte, error) {
	creds, err := c.Credentials(ctx)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, creds.BaseURL+path, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	applyAuthHeaders(req, creds)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("copilot %s HTTP %d: %s", path, resp.StatusCode, truncateString(string(body), 350))
	}
	return body, nil
}

func extractMessageContent(v any) string {
	switch val := v.(type) {
	case string:
		return val
	case []any:
		var parts []string
		for _, item := range val {
			if m, ok := item.(map[string]any); ok {
				if txt, ok := m["text"].(string); ok {
					parts = append(parts, txt)
				}
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

func truncateString(s string, limit int) string {
	s = strings.TrimSpace(s)
	if len(s) <= limit {
		return s
	}
	return s[:limit] + "..."
}
