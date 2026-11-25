package mcp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/ekroon/voicetune/internal/engine"
)

const (
	maxPersistedFiles = 100
	maxPersistedAge   = 30 * 24 * time.Hour
)

func isSafeStateID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for _, r := range id {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' && r != '-' {
			return false
		}
	}
	return true
}

func (s *Server) stateFilePath(bucket, id string) string {
	if strings.TrimSpace(s.StateDir) == "" || !isSafeStateID(id) {
		return ""
	}
	return filepath.Join(s.StateDir, bucket, id+".json")
}

func writeJSONAtomic(path string, v any) error {
	if path == "" {
		return nil
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*.json")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func pruneStateDir(dir string) {
	if strings.TrimSpace(dir) == "" {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type fileEntry struct {
		path    string
		modTime time.Time
	}
	now := time.Now()
	var kept []fileEntry
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") || strings.HasPrefix(e.Name(), ".tmp-") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		full := filepath.Join(dir, e.Name())
		if now.Sub(info.ModTime()) > maxPersistedAge {
			_ = os.Remove(full)
			continue
		}
		kept = append(kept, fileEntry{path: full, modTime: info.ModTime()})
	}
	if len(kept) <= maxPersistedFiles {
		return
	}
	sort.Slice(kept, func(i, j int) bool {
		return kept[i].modTime.After(kept[j].modTime)
	})
	for _, old := range kept[maxPersistedFiles:] {
		_ = os.Remove(old.path)
	}
}

func (s *Server) saveSessionDisk(sess *draftSession) {
	if sess == nil {
		return
	}
	sess.UpdatedAt = time.Now().UTC()
	p := s.stateFilePath("sessions", sess.ID)
	if p == "" {
		return
	}
	_ = writeJSONAtomic(p, sess)
}

func (s *Server) loadSessionDisk(id string) (*draftSession, bool) {
	p := s.stateFilePath("sessions", id)
	if p == "" {
		return nil, false
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil, false
	}
	var sess draftSession
	if err := json.Unmarshal(raw, &sess); err != nil || sess.ID == "" {
		return nil, false
	}
	return &sess, true
}

func (s *Server) savePendingEditDisk(pe pendingEdit) {
	p := s.stateFilePath("pending_edits", pe.ID)
	if p == "" {
		return
	}
	_ = writeJSONAtomic(p, pe)
}

func (s *Server) popPendingEditDisk(id string) (pendingEdit, bool) {
	p := s.stateFilePath("pending_edits", id)
	if p == "" {
		return pendingEdit{}, false
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return pendingEdit{}, false
	}
	_ = os.Remove(p)
	var pe pendingEdit
	if err := json.Unmarshal(raw, &pe); err != nil {
		return pendingEdit{}, false
	}
	return pe, true
}

func (s *Server) deletePendingEditDisk(id string) {
	if p := s.stateFilePath("pending_edits", id); p != "" {
		_ = os.Remove(p)
	}
}

func (s *Server) saveSyncPlanDisk(id string, plan engine.SyncPlan) {
	p := s.stateFilePath("sync_plans", id)
	if p == "" {
		return
	}
	_ = writeJSONAtomic(p, plan)
}

func (s *Server) popSyncPlanDisk(id string) (engine.SyncPlan, bool) {
	p := s.stateFilePath("sync_plans", id)
	if p == "" {
		return engine.SyncPlan{}, false
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return engine.SyncPlan{}, false
	}
	_ = os.Remove(p)
	var plan engine.SyncPlan
	if err := json.Unmarshal(raw, &plan); err != nil {
		return engine.SyncPlan{}, false
	}
	return plan, true
}

func (s *Server) deleteSyncPlanDisk(id string) {
	if p := s.stateFilePath("sync_plans", id); p != "" {
		_ = os.Remove(p)
	}
}
