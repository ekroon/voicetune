package copilot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	defaultAPIBaseURL     = "https://api.githubcopilot.com"
	defaultGitHubAPIURL   = "https://api.github.com"
	defaultIntegrationID  = "copilot-developer-cli"
	exchangeIntegrationID = "vscode-chat"
	defaultEditorVersion  = "vscode/1.99.0"
)

// AuthMode describes how Copilot credentials were obtained.
type AuthMode string

const (
	AuthModeDirect   AuthMode = "direct-token"
	AuthModeExchange AuthMode = "oauth-exchange"
)

// Credentials holds a ready-to-use Copilot API bearer token and target endpoint.
type Credentials struct {
	Token         string
	BaseURL       string
	IntegrationID string
	EditorVersion string
	Source        string
	Mode          AuthMode
	ExpiresAt     time.Time
}

// TokenProvider resolves and refreshes Copilot API credentials.
type TokenProvider interface {
	Credentials(ctx context.Context) (Credentials, error)
}

// DefaultTokenProvider discovers Copilot credentials from environment variables,
// gh CLI, or ~/.config/github-copilot/{apps,hosts}.json.
type DefaultTokenProvider struct {
	HTTPClient    *http.Client
	GitHubAPIURL  string
	APIBaseURL    string
	ConfigDir     string
	SkipGHCLI     bool
	mu            sync.Mutex
	cached        Credentials
	hasCached     bool
	oauthToken    string
	oauthSource   string
}

// NewDefaultTokenProvider builds a TokenProvider using standard local sources.
func NewDefaultTokenProvider() *DefaultTokenProvider {
	base := strings.TrimRight(os.Getenv("COPILOT_API_URL"), "/")
	if base == "" {
		base = defaultAPIBaseURL
	}
	return &DefaultTokenProvider{
		HTTPClient:   &http.Client{Timeout: 20 * time.Second},
		GitHubAPIURL: defaultGitHubAPIURL,
		APIBaseURL:   base,
	}
}

// Credentials returns valid Copilot credentials, refreshing exchanged tokens before expiry.
func (p *DefaultTokenProvider) Credentials(ctx context.Context) (Credentials, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.hasCached && (p.cached.ExpiresAt.IsZero() || time.Now().Add(90*time.Second).Before(p.cached.ExpiresAt)) {
		return p.cached, nil
	}

	// If we previously resolved an OAuth token that needs exchange, refresh directly.
	if p.oauthToken != "" {
		creds, err := p.exchangeOAuthToken(ctx, p.oauthToken, p.oauthSource)
		if err == nil {
			p.cached = creds
			p.hasCached = true
			return creds, nil
		}
	}

	var failures []string

	// 1. Explicit env token overrides.
	for _, envName := range []string{"VOICETUNE_TOKEN", "COPILOT_TOKEN"} {
		if tok := strings.TrimSpace(os.Getenv(envName)); tok != "" {
			creds := Credentials{
				Token:         tok,
				BaseURL:       p.baseURL(),
				IntegrationID: defaultIntegrationID,
				Source:        "env:" + envName,
				Mode:          AuthModeDirect,
			}
			p.cached = creds
			p.hasCached = true
			return creds, nil
		}
	}

	// 2. GH_TOKEN / GITHUB_TOKEN env vars (try direct CAPI first, then token exchange).
	for _, envName := range []string{"GH_TOKEN", "GITHUB_TOKEN"} {
		if tok := strings.TrimSpace(os.Getenv(envName)); tok != "" {
			if creds, err := p.tryDirectOrExchange(ctx, tok, "env:"+envName); err == nil {
				p.cached = creds
				p.hasCached = true
				return creds, nil
			} else {
				failures = append(failures, fmt.Sprintf("%s: %v", envName, err))
			}
		}
	}

	// 3. `gh auth token` CLI fallback.
	if !p.SkipGHCLI {
		if tok, err := readGHAuthToken(ctx); err == nil && tok != "" {
			if creds, err := p.tryDirectOrExchange(ctx, tok, "gh-cli"); err == nil {
				p.cached = creds
				p.hasCached = true
				return creds, nil
			} else {
				failures = append(failures, fmt.Sprintf("gh auth token: %v", err))
			}
		}
	}

	// 4. Local Copilot config files (~/.config/github-copilot/apps.json or hosts.json).
	if tok, src, err := p.readCopilotConfigOAuth(); err == nil && tok != "" {
		if creds, err := p.exchangeOAuthToken(ctx, tok, src); err == nil {
			p.oauthToken = tok
			p.oauthSource = src
			p.cached = creds
			p.hasCached = true
			return creds, nil
		} else {
			failures = append(failures, fmt.Sprintf("%s: %v", src, err))
		}
	}

	if len(failures) == 0 {
		return Credentials{}, errors.New("no Copilot credentials found; run `gh auth login` (with copilot scope), sign in to GitHub Copilot, or set COPILOT_TOKEN")
	}
	return Credentials{}, fmt.Errorf("failed to authenticate with Copilot API (%s)", strings.Join(failures, "; "))
}

func (p *DefaultTokenProvider) baseURL() string {
	if p.APIBaseURL != "" {
		return strings.TrimRight(p.APIBaseURL, "/")
	}
	return defaultAPIBaseURL
}

func (p *DefaultTokenProvider) httpClient() *http.Client {
	if p.HTTPClient != nil {
		return p.HTTPClient
	}
	return &http.Client{Timeout: 20 * time.Second}
}

func (p *DefaultTokenProvider) tryDirectOrExchange(ctx context.Context, tok, source string) (Credentials, error) {
	direct := Credentials{
		Token:         tok,
		BaseURL:       p.baseURL(),
		IntegrationID: defaultIntegrationID,
		Source:        source,
		Mode:          AuthModeDirect,
	}
	if err := p.probeModels(ctx, direct); err == nil {
		return direct, nil
	}
	if exchanged, err := p.exchangeOAuthToken(ctx, tok, source); err == nil {
		p.oauthToken = tok
		p.oauthSource = source
		return exchanged, nil
	} else {
		return Credentials{}, err
	}
}

func (p *DefaultTokenProvider) probeModels(ctx context.Context, creds Credentials) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, creds.BaseURL+"/models", nil)
	if err != nil {
		return err
	}
	applyAuthHeaders(req, creds)
	resp, err := p.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

func (p *DefaultTokenProvider) exchangeOAuthToken(ctx context.Context, oauthToken, source string) (Credentials, error) {
	ghBase := strings.TrimRight(p.GitHubAPIURL, "/")
	if ghBase == "" {
		ghBase = defaultGitHubAPIURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ghBase+"/copilot_internal/v2/token", nil)
	if err != nil {
		return Credentials{}, err
	}
	req.Header.Set("Authorization", "token "+oauthToken)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "GithubCopilot/1.0")

	resp, err := p.httpClient().Do(req)
	if err != nil {
		return Credentials{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Credentials{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return Credentials{}, fmt.Errorf("token exchange HTTP %d", resp.StatusCode)
	}

	var parsed struct {
		Token     string            `json:"token"`
		ExpiresAt int64             `json:"expires_at"`
		Endpoints map[string]string `json:"endpoints"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return Credentials{}, fmt.Errorf("decode token exchange: %w", err)
	}
	if parsed.Token == "" {
		return Credentials{}, errors.New("token exchange returned empty token")
	}

	base := p.baseURL()
	if apiURL := strings.TrimRight(parsed.Endpoints["api"], "/"); apiURL != "" && os.Getenv("COPILOT_API_URL") == "" {
		base = apiURL
	}

	var exp time.Time
	if parsed.ExpiresAt > 0 {
		exp = time.Unix(parsed.ExpiresAt, 0)
	}
	return Credentials{
		Token:         parsed.Token,
		BaseURL:       base,
		IntegrationID: exchangeIntegrationID,
		EditorVersion: defaultEditorVersion,
		Source:        source,
		Mode:          AuthModeExchange,
		ExpiresAt:     exp,
	}, nil
}

func (p *DefaultTokenProvider) readCopilotConfigOAuth() (string, string, error) {
	cfgDir := p.ConfigDir
	if cfgDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", "", err
		}
		cfgDir = filepath.Join(home, ".config", "github-copilot")
	}

	for _, name := range []string{"apps.json", "hosts.json"} {
		path := filepath.Join(cfgDir, name)
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var entries map[string]struct {
			OAuthToken string `json:"oauth_token"`
		}
		if err := json.Unmarshal(data, &entries); err != nil {
			continue
		}
		for _, entry := range entries {
			if tok := strings.TrimSpace(entry.OAuthToken); tok != "" {
				return tok, path, nil
			}
		}
	}
	return "", "", os.ErrNotExist
}

func readGHAuthToken(ctx context.Context) (string, error) {
	ghPath, err := exec.LookPath("gh")
	if err != nil {
		for _, candidate := range []string{"/opt/homebrew/bin/gh", "/usr/local/bin/gh", "/usr/bin/gh"} {
			if info, statErr := os.Stat(candidate); statErr == nil && !info.IsDir() {
				ghPath = candidate
				err = nil
				break
			}
		}
		if err != nil {
			return "", err
		}
	}
	tctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(tctx, ghPath, "auth", "token").Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func applyAuthHeaders(req *http.Request, creds Credentials) {
	req.Header.Set("Authorization", "Bearer "+creds.Token)
	req.Header.Set("Accept", "application/json")
	if creds.IntegrationID != "" {
		req.Header.Set("Copilot-Integration-Id", creds.IntegrationID)
	}
	if creds.EditorVersion != "" {
		req.Header.Set("Editor-Version", creds.EditorVersion)
	}
}
