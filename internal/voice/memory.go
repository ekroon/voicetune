package voice

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Rule is a learned writing preference extracted from feedback, edits, or choices.
type Rule struct {
	ID             string    `json:"id"`
	Text           string    `json:"text"`
	DocType        string    `json:"doc_type"` // "all" or a specific doc type
	Source         string    `json:"source"`   // "feedback", "edit", "choice", "manual"
	Reinforcements int       `json:"reinforcements"`
	CreatedAt      time.Time `json:"created_at"`
	LastUsedAt     time.Time `json:"last_used_at"`
}

// GoldenPair records a concrete before->after contrast from user edits or strong preferences.
type GoldenPair struct {
	ID        string    `json:"id"`
	Before    string    `json:"before"`
	After     string    `json:"after"`
	DocType   string    `json:"doc_type"`
	Note      string    `json:"note,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// UnitEvent tracks convergence telemetry for one completed unit.
type UnitEvent struct {
	DocType        string    `json:"doc_type"`
	UnitMode       string    `json:"unit_mode"`
	Rounds         int       `json:"rounds"`
	FirstTryAccept bool      `json:"first_try_accept"`
	PickedRank     int       `json:"picked_rank"` // 1-based, 0 if manually written/edited
	EditRatio      float64   `json:"edit_ratio"`
	DecisionScore  float64   `json:"decision_score"`
	Timestamp      time.Time `json:"timestamp"`
}

// MemoryData is the persisted learning state for one voice profile.
type MemoryData struct {
	ProfileID       string       `json:"profile_id"`
	ProfileName     string       `json:"profile_name"`
	Rules           []Rule       `json:"rules"`
	GoldenPairs     []GoldenPair `json:"golden_pairs"`
	RejectedPhrases []string     `json:"rejected_phrases,omitempty"`
	Events          []UnitEvent  `json:"events"`
	UpdatedAt       time.Time    `json:"updated_at"`
}

// Stats summarizes learning progress and convergence.
type Stats struct {
	TotalUnits            int     `json:"total_units"`
	RulesCount            int     `json:"rules_count"`
	GoldenPairsCount      int     `json:"golden_pairs_count"`
	FirstTryAcceptRate    float64 `json:"first_try_accept_rate"`
	AvgRoundsPerUnit      float64 `json:"avg_rounds_per_unit"`
	AvgEditRatio          float64 `json:"avg_edit_ratio"`
	EarlyFirstTryRate     float64 `json:"early_first_try_rate,omitempty"`
	RecentFirstTryRate    float64 `json:"recent_first_try_rate,omitempty"`
	EarlyAvgRounds        float64 `json:"early_avg_rounds,omitempty"`
	RecentAvgRounds       float64 `json:"recent_avg_rounds,omitempty"`
	HasTrendComparison    bool    `json:"has_trend_comparison"`
}

// Store manages persisted learning memory and cached embeddings for a voice profile.
type Store struct {
	mu            sync.Mutex
	memoryPath    string
	embedPath     string
	data          MemoryData
	embedCache    map[string][]float64
	embedLoaded   bool
}

// OpenStore loads (or initializes) the persistent learning store for the given profile.
func OpenStore(profile Profile) (*Store, error) {
	baseDir := filepath.Join(ConfigDir(), "profiles", profile.ID)
	return OpenStoreAt(baseDir, profile.ID, profile.Name)
}

// OpenStoreAt opens a learning store rooted at baseDir.
func OpenStoreAt(baseDir, profileID, profileName string) (*Store, error) {
	if err := os.MkdirAll(baseDir, 0o755); err != nil {
		return nil, err
	}
	s := &Store{
		memoryPath: filepath.Join(baseDir, "memory.json"),
		embedPath:  filepath.Join(baseDir, "embeddings.json"),
		data: MemoryData{
			ProfileID:   profileID,
			ProfileName: profileName,
		},
		embedCache: make(map[string][]float64),
	}
	if raw, err := os.ReadFile(s.memoryPath); err == nil {
		if err := json.Unmarshal(raw, &s.data); err != nil {
			return nil, fmt.Errorf("read memory store %s: %w", s.memoryPath, err)
		}
	}
	if s.data.ProfileID == "" {
		s.data.ProfileID = profileID
	}
	if s.data.ProfileName == "" {
		s.data.ProfileName = profileName
	}
	return s, nil
}

// Path returns the path to memory.json.
func (s *Store) Path() string {
	return s.memoryPath
}

// AddRule inserts a rule or reinforces an equivalent existing rule.
func (s *Store) AddRule(text, docType, source string) (Rule, bool, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return Rule{}, false, nil
	}
	if strings.TrimSpace(docType) == "" {
		docType = "all"
	}
	if strings.TrimSpace(source) == "" {
		source = "feedback"
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UTC()
	for i := range s.data.Rules {
		existing := &s.data.Rules[i]
		sameDoc := existing.DocType == docType || existing.DocType == "all" || docType == "all"
		if sameDoc && (strings.EqualFold(existing.Text, text) || LexicalOverlap(existing.Text, text) >= 0.65) {
			existing.Reinforcements++
			existing.LastUsedAt = now
			if len(text) > len(existing.Text) && len(text) <= 180 {
				existing.Text = text
			}
			if docType == "all" {
				existing.DocType = "all"
			}
			s.data.UpdatedAt = now
			if err := s.saveLocked(); err != nil {
				return Rule{}, false, err
			}
			return *existing, false, nil
		}
	}

	r := Rule{
		ID:             shortID(text + docType),
		Text:           text,
		DocType:        docType,
		Source:         source,
		Reinforcements: 1,
		CreatedAt:      now,
		LastUsedAt:     now,
	}
	s.data.Rules = append(s.data.Rules, r)
	s.data.UpdatedAt = now
	if err := s.saveLocked(); err != nil {
		return Rule{}, false, err
	}
	return r, true, nil
}

// RemoveRule removes a rule by ID or 1-based index string.
func (s *Store) RemoveRule(idOrPrefix string) (bool, error) {
	idOrPrefix = strings.TrimSpace(idOrPrefix)
	s.mu.Lock()
	defer s.mu.Unlock()

	for i, r := range s.data.Rules {
		if r.ID == idOrPrefix || strings.HasPrefix(r.ID, idOrPrefix) {
			s.data.Rules = append(s.data.Rules[:i], s.data.Rules[i+1:]...)
			s.data.UpdatedAt = time.Now().UTC()
			return true, s.saveLocked()
		}
	}
	return false, nil
}

// ClearRules removes all learned rules (and optionally pairs/phrases if resetAll).
func (s *Store) ClearRules(resetAll bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data.Rules = nil
	if resetAll {
		s.data.GoldenPairs = nil
		s.data.RejectedPhrases = nil
		s.data.Events = nil
	}
	s.data.UpdatedAt = time.Now().UTC()
	return s.saveLocked()
}

// AddGoldenPair stores a before->after preference pair, capping storage at 80 most recent pairs.
func (s *Store) AddGoldenPair(before, after, docType, note string) error {
	before = strings.TrimSpace(before)
	after = strings.TrimSpace(after)
	if before == "" || after == "" || strings.EqualFold(before, after) {
		return nil
	}
	if strings.TrimSpace(docType) == "" {
		docType = "general"
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UTC()
	s.data.GoldenPairs = append(s.data.GoldenPairs, GoldenPair{
		ID:        shortID(before + "->" + after + now.Format(time.RFC3339Nano)),
		Before:    before,
		After:     after,
		DocType:   docType,
		Note:      strings.TrimSpace(note),
		CreatedAt: now,
	})
	if len(s.data.GoldenPairs) > 80 {
		s.data.GoldenPairs = s.data.GoldenPairs[len(s.data.GoldenPairs)-80:]
	}
	s.data.UpdatedAt = now
	return s.saveLocked()
}

// AddRejectedPhrases appends unique banned/avoided phrases learned from user feedback.
func (s *Store) AddRejectedPhrases(phrases []string) error {
	if len(phrases) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	existing := make(map[string]struct{}, len(s.data.RejectedPhrases))
	for _, p := range s.data.RejectedPhrases {
		existing[strings.ToLower(p)] = struct{}{}
	}
	changed := false
	for _, p := range phrases {
		clean := strings.TrimSpace(strings.Trim(p, `"'`))
		if len(clean) < 2 {
			continue
		}
		low := strings.ToLower(clean)
		if _, ok := existing[low]; !ok {
			existing[low] = struct{}{}
			s.data.RejectedPhrases = append(s.data.RejectedPhrases, low)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	s.data.UpdatedAt = time.Now().UTC()
	return s.saveLocked()
}

// RemoveRejectedPhrase deletes an avoided phrase by case-insensitive exact match.
func (s *Store) RemoveRejectedPhrase(phrase string) (bool, error) {
	phrase = strings.ToLower(strings.TrimSpace(phrase))
	if phrase == "" {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	for i, p := range s.data.RejectedPhrases {
		if strings.EqualFold(p, phrase) {
			s.data.RejectedPhrases = append(s.data.RejectedPhrases[:i], s.data.RejectedPhrases[i+1:]...)
			s.data.UpdatedAt = time.Now().UTC()
			return true, s.saveLocked()
		}
	}
	return false, nil
}

// RecordEvent appends a convergence telemetry record.
func (s *Store) RecordEvent(ev UnitEvent) error {
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data.Events = append(s.data.Events, ev)
	if len(s.data.Events) > 500 {
		s.data.Events = s.data.Events[len(s.data.Events)-500:]
	}
	s.data.UpdatedAt = ev.Timestamp
	return s.saveLocked()
}

// Snapshot returns a copy of the full MemoryData with non-nil slices for clean JSON output.
func (s *Store) Snapshot() MemoryData {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := s.data
	cp.Rules = make([]Rule, len(s.data.Rules))
	copy(cp.Rules, s.data.Rules)
	cp.GoldenPairs = make([]GoldenPair, len(s.data.GoldenPairs))
	copy(cp.GoldenPairs, s.data.GoldenPairs)
	cp.RejectedPhrases = make([]string, len(s.data.RejectedPhrases))
	copy(cp.RejectedPhrases, s.data.RejectedPhrases)
	cp.Events = make([]UnitEvent, len(s.data.Events))
	copy(cp.Events, s.data.Events)
	return cp
}

// ActiveRules returns up to limit rules prioritized by docType match, reinforcements, and recency.
func (s *Store) ActiveRules(docType string, limit int) []Rule {
	s.mu.Lock()
	rules := append([]Rule(nil), s.data.Rules...)
	s.mu.Unlock()

	docType = strings.ToLower(strings.TrimSpace(docType))
	var filtered []Rule
	for _, r := range rules {
		rd := strings.ToLower(strings.TrimSpace(r.DocType))
		if rd == "" || rd == "all" || rd == "general" || docType == "" || rd == docType {
			filtered = append(filtered, r)
		}
	}
	sort.Slice(filtered, func(i, j int) bool {
		// Exact docType match first, then higher reinforcements, then most recently used.
		mi := strings.EqualFold(filtered[i].DocType, docType) && docType != "" && docType != "all"
		mj := strings.EqualFold(filtered[j].DocType, docType) && docType != "" && docType != "all"
		if mi != mj {
			return mi
		}
		if filtered[i].Reinforcements != filtered[j].Reinforcements {
			return filtered[i].Reinforcements > filtered[j].Reinforcements
		}
		return filtered[i].LastUsedAt.After(filtered[j].LastUsedAt)
	})
	if limit > 0 && len(filtered) > limit {
		return filtered[:limit]
	}
	return filtered
}

// RejectedPhrases returns learned phrases to avoid.
func (s *Store) RejectedPhrases() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.data.RejectedPhrases...)
}

// Stats calculates aggregate and convergence trend metrics.
func (s *Store) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()

	st := Stats{
		TotalUnits:       len(s.data.Events),
		RulesCount:       len(s.data.Rules),
		GoldenPairsCount: len(s.data.GoldenPairs),
	}
	if len(s.data.Events) == 0 {
		return st
	}

	var firstTry, totalRounds int
	var totalEdit float64
	for _, ev := range s.data.Events {
		if ev.FirstTryAccept {
			firstTry++
		}
		totalRounds += ev.Rounds
		totalEdit += ev.EditRatio
	}
	n := float64(len(s.data.Events))
	st.FirstTryAcceptRate = round3(float64(firstTry) / n)
	st.AvgRoundsPerUnit = round3(float64(totalRounds) / n)
	st.AvgEditRatio = round3(totalEdit / n)

	// Compare first half vs second half when at least 4 units exist.
	if len(s.data.Events) >= 4 {
		mid := len(s.data.Events) / 2
		early := s.data.Events[:mid]
		recent := s.data.Events[mid:]
		st.HasTrendComparison = true
		st.EarlyFirstTryRate, st.EarlyAvgRounds = summarizeWindow(early)
		st.RecentFirstTryRate, st.RecentAvgRounds = summarizeWindow(recent)
	}
	return st
}

func summarizeWindow(evs []UnitEvent) (float64, float64) {
	if len(evs) == 0 {
		return 0, 0
	}
	var ft, rounds int
	for _, e := range evs {
		if e.FirstTryAccept {
			ft++
		}
		rounds += e.Rounds
	}
	n := float64(len(evs))
	return round3(float64(ft) / n), round3(float64(rounds) / n)
}

// GetEmbedding returns a cached embedding vector by content hash.
func (s *Store) GetEmbedding(text string) ([]float64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadEmbedCacheLocked()
	vec, ok := s.embedCache[contentHash(text)]
	return vec, ok
}

// PutEmbeddings saves content embeddings to the local cache.
func (s *Store) PutEmbeddings(entries map[string][]float64) {
	if len(entries) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadEmbedCacheLocked()
	for txt, vec := range entries {
		if len(vec) > 0 {
			s.embedCache[contentHash(txt)] = vec
		}
	}
	_ = writeAtomicJSON(s.embedPath, s.embedCache)
}

func (s *Store) loadEmbedCacheLocked() {
	if s.embedLoaded {
		return
	}
	s.embedLoaded = true
	raw, err := os.ReadFile(s.embedPath)
	if err != nil {
		return
	}
	var parsed map[string][]float64
	if json.Unmarshal(raw, &parsed) == nil && parsed != nil {
		s.embedCache = parsed
	}
}

func (s *Store) saveLocked() error {
	return writeAtomicJSON(s.memoryPath, s.data)
}

func writeAtomicJSON(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func contentHash(s string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(s)))
	return hex.EncodeToString(sum[:12])
}

func shortID(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:4])
}

func round3(v float64) float64 {
	return math.Round(v*1000) / 1000
}
