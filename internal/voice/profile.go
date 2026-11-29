package voice

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// Sample represents one writing sample file from the voice profile.
type Sample struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	Content string `json:"content"`
}

// Profile represents a discovered or initialized writing voice configuration
// (compatible with Copilot voice plugins like my-voice as well as standalone directories).
type Profile struct {
	ID               string   `json:"id"`
	Name             string   `json:"name"`
	RootDir          string   `json:"root_dir"`
	SkillDir         string   `json:"skill_dir,omitempty"`
	ProfilePath      string   `json:"profile_path,omitempty"`
	SkillPath        string   `json:"skill_path,omitempty"`
	AgentPath        string   `json:"agent_path,omitempty"`
	SamplesDir       string   `json:"samples_dir,omitempty"`
	ReinstallScript  string   `json:"reinstall_script,omitempty"`
	ProfileText      string   `json:"-"`
	SkillText        string   `json:"-"`
	AgentText        string   `json:"-"`
	Samples          []Sample `json:"-"`
	BannedWords      []string `json:"banned_words,omitempty"`
	PreferredPhrases []string `json:"preferred_phrases,omitempty"`
	BanEmDash        bool     `json:"ban_em_dash"`
	ReadOnlyCache    bool     `json:"read_only_cache"`
}

// Summary returns a concise prompt-friendly digest of the voice profile.
func (p Profile) Summary(maxChars int) string {
	txt := strings.TrimSpace(p.ProfileText)
	if txt == "" {
		txt = strings.TrimSpace(p.SkillText)
	}
	if txt == "" {
		return "No saved voice profile yet. Write naturally, directly, and concisely; avoid corporate jargon, filler, and robotic symmetry."
	}
	if maxChars > 0 && len(txt) > maxChars {
		return strings.TrimSpace(txt[:maxChars]) + "\n..."
	}
	return txt
}

// Discover finds and loads a voice profile.
// If explicitDir is non-empty (or VOICETUNE_VOICE_DIR is set), that path is used directly.
// Otherwise it checks cwd, local Copilot voice plugins (preferring a writable git repo
// counterpart when present), and ~/.config/voicetune/voices/default.
func Discover(explicitDir string) (Profile, error) {
	if explicitDir == "" {
		explicitDir = strings.TrimSpace(os.Getenv("VOICETUNE_VOICE_DIR"))
	}
	if explicitDir != "" {
		dir := expandHome(explicitDir)
		return Load(dir)
	}

	// 1. Current working directory if it contains a voice profile.
	if cwd, err := os.Getwd(); err == nil {
		if hasVoiceFiles(cwd) {
			return Load(cwd)
		}
	}

	// 2. Installed Copilot plugins containing a voice-profile.md, preferring a writable git checkout.
	home, _ := os.UserHomeDir()
	if home != "" {
		if root := findInstalledVoicePlugin(home); root != "" {
			if repoRoot := resolveWritableRepoFromPlugin(root, home); repoRoot != "" && hasVoiceFiles(repoRoot) {
				return Load(repoRoot)
			}
			prof, err := Load(root)
			if err == nil {
				prof.ReadOnlyCache = strings.Contains(root, filepath.Join(".copilot", "installed-plugins"))
				return prof, nil
			}
		}

		// 3. Generic default voicetune voice directory.
		defaultDir := filepath.Join(ConfigDir(), "voices", "default")
		if hasVoiceFiles(defaultDir) {
			return Load(defaultDir)
		}
	}

	// 4. Blank standalone profile so users can start drafting immediately without setup friction.
	defaultDir := filepath.Join(ConfigDir(), "voices", "default")
	return Profile{
		ID:          profileID(defaultDir),
		Name:        "default",
		RootDir:     defaultDir,
		ProfilePath: filepath.Join(defaultDir, "voice-profile.md"),
		SamplesDir:  filepath.Join(defaultDir, "writing-samples"),
		BannedWords: defaultAvoidedWords(),
		BanEmDash:   true,
	}, nil
}

// Load reads a voice profile from a plugin root, skill directory, or plain folder.
func Load(dir string) (Profile, error) {
	abs, err := filepath.Abs(expandHome(dir))
	if err != nil {
		return Profile{}, err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return Profile{}, fmt.Errorf("voice path %s: %w", abs, err)
	}
	if !info.IsDir() {
		// Allow pointing directly at voice-profile.md
		p := Profile{
			ID:          profileID(filepath.Dir(abs)),
			Name:        filepath.Base(filepath.Dir(abs)),
			RootDir:     filepath.Dir(abs),
			ProfilePath: abs,
		}
		data, err := os.ReadFile(abs)
		if err != nil {
			return Profile{}, err
		}
		p.ProfileText = string(data)
		p.parseConstraints()
		return p, nil
	}

	p := Profile{
		ID:      profileID(abs),
		Name:    filepath.Base(abs),
		RootDir: abs,
	}

	// Look for plugin.json name if present.
	if raw, err := os.ReadFile(filepath.Join(abs, "plugin.json")); err == nil {
		var meta struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(raw, &meta) == nil && strings.TrimSpace(meta.Name) != "" {
			p.Name = strings.TrimSpace(meta.Name)
		}
	}

	// Locate skill directory (either root/skills/<name>, or root itself).
	p.SkillDir = findSkillDir(abs)
	if p.SkillDir != "" {
		if path := firstExisting(
			filepath.Join(p.SkillDir, "references", "voice-profile.md"),
			filepath.Join(p.SkillDir, "voice-profile.md"),
		); path != "" {
			p.ProfilePath = path
		}
		if path := firstExisting(filepath.Join(p.SkillDir, "SKILL.md")); path != "" {
			p.SkillPath = path
		}
		if dirPath := firstExistingDir(filepath.Join(p.SkillDir, "writing-samples")); dirPath != "" {
			p.SamplesDir = dirPath
		}
	}

	// Direct-folder fallbacks.
	if p.ProfilePath == "" {
		p.ProfilePath = firstExisting(
			filepath.Join(abs, "references", "voice-profile.md"),
			filepath.Join(abs, "voice-profile.md"),
		)
	}
	if p.SkillPath == "" {
		p.SkillPath = firstExisting(filepath.Join(abs, "SKILL.md"))
	}
	if p.SamplesDir == "" {
		p.SamplesDir = firstExistingDir(filepath.Join(abs, "writing-samples"))
	}

	// Locate agent markdown file if present.
	if agents, _ := filepath.Glob(filepath.Join(abs, "agents", "*.agent.md")); len(agents) > 0 {
		sort.Strings(agents)
		p.AgentPath = agents[0]
	} else if agents, _ := filepath.Glob(filepath.Join(abs, "*.agent.md")); len(agents) > 0 {
		sort.Strings(agents)
		p.AgentPath = agents[0]
	}

	if reinstall := firstExisting(filepath.Join(abs, "scripts", "reinstall-local-plugin.sh")); reinstall != "" {
		p.ReinstallScript = reinstall
	}

	// Read files.
	if p.ProfilePath != "" {
		if b, err := os.ReadFile(p.ProfilePath); err == nil {
			p.ProfileText = string(b)
		}
	}
	if p.SkillPath != "" {
		if b, err := os.ReadFile(p.SkillPath); err == nil {
			p.SkillText = string(b)
		}
	}
	if p.AgentPath != "" {
		if b, err := os.ReadFile(p.AgentPath); err == nil {
			p.AgentText = string(b)
		}
	}

	if p.SamplesDir != "" {
		entries, _ := filepath.Glob(filepath.Join(p.SamplesDir, "*.md"))
		sort.Strings(entries)
		for _, sp := range entries {
			if b, err := os.ReadFile(sp); err == nil {
				content := strings.TrimSpace(string(b))
				if content == "" {
					continue
				}
				p.Samples = append(p.Samples, Sample{
					Name:    strings.TrimSuffix(filepath.Base(sp), ".md"),
					Path:    sp,
					Content: content,
				})
			}
		}
	}

	// Default target paths for sync even if files don't exist yet.
	if p.ProfilePath == "" {
		if p.SkillDir != "" {
			p.ProfilePath = filepath.Join(p.SkillDir, "references", "voice-profile.md")
		} else {
			p.ProfilePath = filepath.Join(abs, "voice-profile.md")
		}
	}
	if p.SamplesDir == "" {
		if p.SkillDir != "" {
			p.SamplesDir = filepath.Join(p.SkillDir, "writing-samples")
		} else {
			p.SamplesDir = filepath.Join(abs, "writing-samples")
		}
	}

	p.parseConstraints()
	return p, nil
}

// InitVoiceDir creates a clean generic voice directory with a starter voice-profile.md
// and writing-samples folder so anyone can start tuning their voice immediately.
func InitVoiceDir(dir, name string) (Profile, error) {
	if strings.TrimSpace(dir) == "" {
		dir = filepath.Join(ConfigDir(), "voices", "default")
	}
	abs, err := filepath.Abs(expandHome(dir))
	if err != nil {
		return Profile{}, err
	}
	if strings.TrimSpace(name) == "" {
		name = filepath.Base(abs)
	}

	samplesDir := filepath.Join(abs, "writing-samples")
	if err := os.MkdirAll(samplesDir, 0o755); err != nil {
		return Profile{}, err
	}

	profilePath := filepath.Join(abs, "voice-profile.md")
	if _, err := os.Stat(profilePath); os.IsNotExist(err) {
		starter := fmt.Sprintf(`# Voice Profile (%s)

## Overview

Direct, human, concise writer. Prefers clear plain language over corporate jargon.

## Tone

- **Register:** Conversational-professional
- **Directness:** High; state the point plainly
- **Honesty:** Open about tradeoffs and unknowns

## Sentence Patterns

- Short to medium sentences; varied paragraph openings
- Context first, then problem, then proposed next step

## Vocabulary

### Avoided words
- "leverage", "utilize", "streamline", "robust", "harness", "cutting-edge", "game-changer", "foster", "bolster"
- "It's worth noting that", "Importantly", "Notably", "Furthermore", "Moreover", "Additionally"

## Anti-Patterns

- Em-dashes (—) for parenthetical clauses; use commas or parentheses instead
- Corporate buzzwords and filler padding
- Overly symmetrical parallel sentences
`, name)
		if err := os.WriteFile(profilePath, []byte(starter), 0o644); err != nil {
			return Profile{}, err
		}
	}

	return Load(abs)
}

// ConfigDir returns the base voicetune config/state directory.
func ConfigDir() string {
	if env := strings.TrimSpace(os.Getenv("VOICETUNE_CONFIG_DIR")); env != "" {
		return expandHome(env)
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" {
		return filepath.Join(xdg, "voicetune")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".voicetune"
	}
	return filepath.Join(home, ".config", "voicetune")
}

func (p *Profile) parseConstraints() {
	combined := p.ProfileText + "\n" + p.SkillText
	lower := strings.ToLower(combined)

	// Detect em-dash ban if mentioned in anti-patterns or rules, or default true if no profile yet.
	if strings.TrimSpace(combined) == "" ||
		strings.Contains(lower, "em-dash") ||
		strings.Contains(lower, "em dash") ||
		strings.Contains(lower, "zero em-dashes") {
		p.BanEmDash = true
	}

	// Extract quoted avoided words and preferred phrases from the profile.
	banned := extractAvoidedWords(combined)
	if len(banned) == 0 {
		banned = defaultAvoidedWords()
	}
	p.BannedWords = banned
	p.PreferredPhrases = extractPreferredPhrases(combined)
}

var quotedTermRe = regexp.MustCompile(`"([^"\n]{2,45})"`)

func extractAvoidedWords(text string) []string {
	lines := strings.Split(text, "\n")
	inAvoidSection := false
	seen := make(map[string]struct{})
	allowed := make(map[string]struct{})
	var rawOut []string

	for _, line := range lines {
		trim := strings.TrimSpace(line)
		low := strings.ToLower(trim)
		if strings.HasPrefix(trim, "#") {
			inAvoidSection = strings.Contains(low, "avoid") || strings.Contains(low, "anti-pattern")
			continue
		}
		// Track terms explicitly marked as allowed/not banned anywhere in the profile so
		// an "excessive transition words" summary in SKILL.md cannot override voice-profile.md.
		if strings.Contains(low, "not banned") || strings.Contains(low, "used occasionally") || strings.Contains(low, "used selectively") {
			for _, m := range quotedTermRe.FindAllStringSubmatch(trim, -1) {
				term := strings.ToLower(strings.TrimSpace(strings.Trim(m[1], ",.;:!?")))
				if len(term) >= 3 {
					allowed[term] = struct{}{}
				}
			}
			continue
		}
		isWordLine := inAvoidSection ||
			strings.HasPrefix(low, "avoid:") ||
			strings.HasPrefix(low, "- avoid:") ||
			strings.HasPrefix(low, "- words:") ||
			strings.HasPrefix(low, "- excessive transition words:") ||
			strings.HasPrefix(low, "- starting sentences with")
		if !isWordLine {
			continue
		}
		for _, m := range quotedTermRe.FindAllStringSubmatch(trim, -1) {
			term := strings.TrimSpace(strings.Trim(m[1], ",.;:!?"))
			termLow := strings.ToLower(term)
			if len(termLow) < 3 {
				continue
			}
			// Skip example phrases that look like full rewrite demos ("a decision was made" -> "I decided").
			if strings.Contains(trim, "→") || strings.Contains(trim, "->") {
				continue
			}
			if _, ok := seen[termLow]; !ok {
				seen[termLow] = struct{}{}
				rawOut = append(rawOut, termLow)
			}
		}
	}

	out := make([]string, 0, len(rawOut))
	for _, w := range rawOut {
		if _, isAllowed := allowed[w]; !isAllowed {
			out = append(out, w)
		}
	}
	return out
}

func extractPreferredPhrases(text string) []string {
	lines := strings.Split(text, "\n")
	inPref := false
	seen := make(map[string]struct{})
	var out []string

	for _, line := range lines {
		trim := strings.TrimSpace(line)
		low := strings.ToLower(trim)
		if strings.HasPrefix(trim, "#") {
			inPref = strings.Contains(low, "preferred") || strings.Contains(low, "characteristic") || strings.Contains(low, "favorite")
			continue
		}
		isInlinePref := strings.HasPrefix(low, "preferred") || strings.HasPrefix(low, "- preferred") || strings.HasPrefix(low, "characteristic")
		if !inPref && !isInlinePref {
			continue
		}
		for _, m := range quotedTermRe.FindAllStringSubmatch(trim, -1) {
			term := strings.TrimSpace(strings.Trim(m[1], ",.;:!?"))
			termLow := strings.ToLower(term)
			if len(termLow) < 3 {
				continue
			}
			if _, ok := seen[termLow]; !ok {
				seen[termLow] = struct{}{}
				out = append(out, termLow)
			}
		}
	}
	return out
}

func defaultAvoidedWords() []string {
	return []string{
		"leverage", "utilize", "streamline", "robust", "harness",
		"cutting-edge", "game-changer", "foster", "bolster", "delve",
		"it's worth noting", "importantly", "notably",
		"furthermore", "moreover", "additionally",
	}
}

func hasVoiceFiles(dir string) bool {
	candidates := []string{
		filepath.Join(dir, "voice-profile.md"),
		filepath.Join(dir, "references", "voice-profile.md"),
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return true
		}
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "skills", "*", "references", "voice-profile.md"))
	return len(matches) > 0
}

func findSkillDir(root string) string {
	if firstExisting(filepath.Join(root, "references", "voice-profile.md"), filepath.Join(root, "SKILL.md")) != "" {
		return root
	}
	matches, _ := filepath.Glob(filepath.Join(root, "skills", "*", "references", "voice-profile.md"))
	if len(matches) > 0 {
		sort.Strings(matches)
		return filepath.Dir(filepath.Dir(matches[0]))
	}
	matches, _ = filepath.Glob(filepath.Join(root, "skills", "*", "SKILL.md"))
	if len(matches) > 0 {
		sort.Strings(matches)
		return filepath.Dir(matches[0])
	}
	return ""
}

func findInstalledVoicePlugin(home string) string {
	bases := []string{
		filepath.Join(home, ".copilot", "installed-plugins", "_direct"),
		filepath.Join(home, ".copilot", "installed-plugins"),
	}
	for _, base := range bases {
		entries, err := os.ReadDir(base)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			cand := filepath.Join(base, e.Name())
			if hasVoiceFiles(cand) {
				return cand
			}
		}
	}
	return ""
}

func resolveWritableRepoFromPlugin(pluginDir, home string) string {
	raw, err := os.ReadFile(filepath.Join(pluginDir, "plugin.json"))
	if err != nil {
		return ""
	}
	var meta struct {
		Repository string `json:"repository"`
	}
	if json.Unmarshal(raw, &meta) != nil || strings.TrimSpace(meta.Repository) == "" {
		return ""
	}
	repo := strings.TrimSpace(meta.Repository)
	repo = strings.TrimPrefix(repo, "https://")
	repo = strings.TrimPrefix(repo, "http://")
	repo = strings.TrimSuffix(repo, ".git")

	var roots []string
	if out, err := exec.Command("ghq", "root").Output(); err == nil {
		if r := strings.TrimSpace(string(out)); r != "" {
			roots = append(roots, r)
		}
	}
	roots = append(roots,
		filepath.Join(home, "develop"),
		filepath.Join(home, "src"),
		filepath.Join(home, "code"),
		filepath.Join(home, "projects"),
	)
	for _, r := range roots {
		cand := filepath.Join(r, filepath.FromSlash(repo))
		if _, err := os.Stat(filepath.Join(cand, ".git")); err == nil {
			return cand
		}
	}
	return ""
}

func firstExisting(paths ...string) string {
	for _, p := range paths {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
	}
	return ""
}

func firstExistingDir(paths ...string) string {
	for _, p := range paths {
		if info, err := os.Stat(p); err == nil && info.IsDir() {
			return p
		}
	}
	return ""
}

func expandHome(path string) string {
	if path == "~" {
		if home, err := os.UserHomeDir(); err == nil {
			return home
		}
	}
	if strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, path[2:])
		}
	}
	return path
}

func profileID(root string) string {
	clean := filepath.Clean(root)
	base := strings.ToLower(filepath.Base(clean))
	var safe strings.Builder
	for _, r := range base {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			safe.WriteRune(r)
		}
	}
	sum := sha256.Sum256([]byte(clean))
	prefix := safe.String()
	if prefix == "" {
		prefix = "voice"
	}
	return prefix + "-" + hex.EncodeToString(sum[:4])
}

// KnownDocTypes lists the supported document types for voice calibration.
var KnownDocTypes = []string{
	"general",
	"slack",
	"github-issue",
	"proposal",
	"adr",
	"discussion",
	"status-update",
	"technical",
}

// IsNonChatDocType reports whether a document type prefers topic-led framing
// over repetitive first-person openers.
func IsNonChatDocType(docType string) bool {
	return slices.Contains([]string{"github-issue", "proposal", "adr", "technical"}, strings.ToLower(strings.TrimSpace(docType)))
}
