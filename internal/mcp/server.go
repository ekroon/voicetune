package mcp

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ekroon/voicetune/internal/engine"
	"github.com/ekroon/voicetune/internal/selfupdate"
	"github.com/ekroon/voicetune/internal/voice"
)

const (
	protocolVersion    = "2024-11-05"
	serverInstructions = "Use voicetune whenever the user asks to write, draft, or rewrite text in their personal voice or style. " +
		"Start multi-paragraph or line-by-line drafts with voice_start_session; use voice_rewrite for a rewrite with substantial purpose, audience, background, or preservation context; use voice_propose for a quick single-passage rewrite. " +
		"Always give the user the option to pick a proposal, give feedback to revise, or supply their own phrasing (with an optional reason in one message, or marked content-only via learn_mode=\"skip\") if none of the options fit. " +
		"Learn at the same time: whenever the user picks an option, critiques tone or wording, asks for a revision, or supplies their own phrasing/edit, " +
		"call voice_feedback (with the active session_id, or standalone with proposed_text/edited_text/rejected_texts/feedback) so preferences persist across future sessions and show briefly what was learned. " +
		"IMPORTANT: If voice_feedback returns needs_clarification=true with a pending_edit_id (because the user's phrasing diverged heavily with no stated reason), do NOT assume a style rule — ask the user whether it was a content/scope change only or a reusable style preference and why, then resolve it with voice_feedback(action=\"clarify\", pending_edit_id=..., learn_mode=\"skip\"|\"force\", feedback=...). " +
		"When the user wants to promote learned rules into their voice profile, preview with voice_sync_profile(apply=false) and apply using the returned plan_id after confirmation."
)

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type draftSession struct {
	ID             string
	DocType        string
	UnitMode       voice.UnitMode
	OptionsCount   int
	Units          []voice.Unit
	CurrentIndex   int
	Accepted       []string
	HasAccepted    []bool
	LastOptions    []engine.Candidate
	FeedbackNotes  []string
	RejectedDrafts []string
	CurrentRounds  int
	UpdatedAt      time.Time
}

type pendingEdit struct {
	ID       string
	Proposed string
	Edited   string
	DocType  string
}

const (
	maxSessions     = 64
	maxSyncPlans    = 16
	maxPendingEdits = 32
	handoffEnvVar   = "VOICETUNE_MCP_HANDOFF"
)

type reexecPlan struct {
	BinaryPath string
	Args       []string
}

type handoffState struct {
	Framed       bool                       `json:"framed"`
	Sessions     map[string]*draftSession   `json:"sessions,omitempty"`
	SessionOrder []string                   `json:"session_order,omitempty"`
	SyncPlans    map[string]engine.SyncPlan `json:"sync_plans,omitempty"`
	SyncOrder    []string                   `json:"sync_order,omitempty"`
	PendingEdits map[string]pendingEdit     `json:"pending_edits,omitempty"`
	PendingOrder []string                   `json:"pending_order,omitempty"`
}

// Server implements an MCP JSON-RPC 2.0 server over stdio exposing voicetune tools and resources.
type Server struct {
	Engine          *engine.Engine
	Version         string
	StateDir        string
	BinaryID        selfupdate.BinaryIdentity
	ReexecArgs      []string
	canReexecFn     func() bool
	reexecFn        func(binaryPath string, args []string, extraEnv []string) error
	latestReleaseFn func(ctx context.Context, repo string) (selfupdate.ReleaseInfo, error)
	upgradeFn       func(ctx context.Context, opts selfupdate.UpgradeOptions) (selfupdate.UpgradeResult, error)
	mu              sync.Mutex
	sessions        map[string]*draftSession
	sessionOrder    []string
	syncPlans       map[string]engine.SyncPlan
	syncOrder       []string
	pendingEdits    map[string]pendingEdit
	pendingOrder    []string
	pendingReexec   *reexecPlan
}

// NewServer creates a new stdio MCP server backed by eng.
func NewServer(eng *engine.Engine, version string) *Server {
	if version == "" {
		version = "0.1.0"
	}
	return &Server{
		Engine:          eng,
		Version:         version,
		StateDir:        filepath.Join(voice.ConfigDir(), "mcp-state"),
		BinaryID:        selfupdate.CaptureBinaryIdentity(version),
		ReexecArgs:      []string{"mcp"},
		canReexecFn:     selfupdate.CanReexec,
		reexecFn:        selfupdate.Reexec,
		latestReleaseFn: selfupdate.LatestRelease,
		upgradeFn:       selfupdate.Upgrade,
		sessions:        make(map[string]*draftSession),
		syncPlans:       make(map[string]engine.SyncPlan),
		pendingEdits:    make(map[string]pendingEdit),
	}
}

// Serve processes MCP JSON-RPC requests from in and writes responses to out until EOF or ctx cancellation.
// Supports both newline-delimited JSON-RPC (standard MCP stdio) and Content-Length framed messages.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	reader := bufio.NewReader(in)
	var writeMu sync.Mutex

	if handoffPath := strings.TrimSpace(os.Getenv(handoffEnvVar)); handoffPath != "" {
		_ = os.Unsetenv(handoffEnvVar)
		if framed, restored := s.restoreHandoff(handoffPath); restored {
			_ = writeMessage(out, &writeMu, framed, map[string]any{
				"jsonrpc": "2.0",
				"method":  "notifications/tools/list_changed",
			})
		}
	}

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		payload, framed, err := readMessage(reader)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if len(payload) == 0 {
			continue
		}

		var req rpcRequest
		if err := json.Unmarshal(payload, &req); err != nil {
			_ = writeMessage(out, &writeMu, framed, rpcResponse{
				JSONRPC: "2.0",
				Error:   &rpcError{Code: -32700, Message: "parse error: " + err.Error()},
			})
			continue
		}

		resp, hasResp := s.handleRequest(ctx, req)
		if hasResp {
			if err := writeMessage(out, &writeMu, framed, resp); err != nil {
				return err
			}
		}

		if plan := s.takePendingReexec(); plan != nil {
			var extraEnv []string
			if handoffPath, err := s.writeHandoff(framed); err == nil && handoffPath != "" {
				extraEnv = append(extraEnv, handoffEnvVar+"="+handoffPath)
			}
			if err := s.reexecFn(plan.BinaryPath, plan.Args, extraEnv); err != nil {
				return fmt.Errorf("in-process reload failed: %w", err)
			}
			return nil
		}
	}
}

func (s *Server) handleRequest(ctx context.Context, req rpcRequest) (rpcResponse, bool) {
	isNotification := len(req.ID) == 0 || string(req.ID) == "null"
	reply := func(result any, rpcErr *rpcError) (rpcResponse, bool) {
		if isNotification {
			return rpcResponse{}, false
		}
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  result,
			Error:   rpcErr,
		}, true
	}

	switch req.Method {
	case "initialize":
		clientVer := protocolVersion
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if json.Unmarshal(req.Params, &params) == nil && params.ProtocolVersion != "" {
			clientVer = params.ProtocolVersion
		}
		return reply(map[string]any{
			"protocolVersion": clientVer,
			"capabilities": map[string]any{
				"tools":     map[string]any{"listChanged": true},
				"resources": map[string]any{},
			},
			"serverInfo": map[string]any{
				"name":    "voicetune",
				"version": s.Version,
			},
			"instructions": serverInstructions,
		}, nil)

	case "notifications/initialized", "notifications/cancelled":
		return rpcResponse{}, false

	case "ping":
		return reply(map[string]any{}, nil)

	case "tools/list":
		return reply(map[string]any{"tools": toolDefinitions()}, nil)

	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return reply(nil, &rpcError{Code: -32602, Message: "invalid params: " + err.Error()})
		}
		result, err := s.callTool(ctx, params.Name, params.Arguments)
		if err != nil {
			return reply(map[string]any{
				"content": []map[string]any{{"type": "text", "text": "Error: " + err.Error()}},
				"isError": true,
			}, nil)
		}
		summary := summarizeToolResult(params.Name, result)
		return reply(map[string]any{
			"content":           []map[string]any{{"type": "text", "text": summary}},
			"structuredContent": result,
		}, nil)

	case "resources/list":
		return reply(map[string]any{
			"resources": []map[string]any{
				{"uri": "voicetune://profile", "name": "Voice Profile", "mimeType": "text/markdown", "description": "Active voice-profile.md content"},
				{"uri": "voicetune://rules", "name": "Learned Style Rules", "mimeType": "application/json", "description": "Persisted style rules and avoided phrases"},
				{"uri": "voicetune://stats", "name": "Convergence Stats", "mimeType": "application/json", "description": "Acceptance and convergence metrics"},
			},
		}, nil)

	case "resources/read":
		var params struct {
			URI string `json:"uri"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return reply(nil, &rpcError{Code: -32602, Message: "invalid params"})
		}
		return s.readResource(params.URI, reply)

	default:
		return reply(nil, &rpcError{Code: -32601, Message: "method not found: " + req.Method})
	}
}

func (s *Server) readResource(uri string, reply func(any, *rpcError) (rpcResponse, bool)) (rpcResponse, bool) {
	switch uri {
	case "voicetune://profile":
		return reply(map[string]any{
			"contents": []map[string]any{{
				"uri":      uri,
				"mimeType": "text/markdown",
				"text":     s.Engine.Profile.Summary(0),
			}},
		}, nil)
	case "voicetune://rules":
		snap := s.Engine.Store.Snapshot()
		raw, _ := json.MarshalIndent(map[string]any{
			"voice":            s.Engine.Profile.Name,
			"rules":            snap.Rules,
			"rejected_phrases": snap.RejectedPhrases,
		}, "", "  ")
		return reply(map[string]any{
			"contents": []map[string]any{{
				"uri":      uri,
				"mimeType": "application/json",
				"text":     string(raw),
			}},
		}, nil)
	case "voicetune://stats":
		raw, _ := json.MarshalIndent(s.Engine.Store.Stats(), "", "  ")
		return reply(map[string]any{
			"contents": []map[string]any{{
				"uri":      uri,
				"mimeType": "application/json",
				"text":     string(raw),
			}},
		}, nil)
	default:
		return reply(nil, &rpcError{Code: -32002, Message: "resource not found: " + uri})
	}
}

func (s *Server) callTool(ctx context.Context, name string, rawArgs json.RawMessage) (any, error) {
	if len(rawArgs) == 0 {
		rawArgs = []byte("{}")
	}

	switch name {
	case "voice_status":
		return s.toolStatus(ctx, rawArgs)
	case "voice_start_session":
		return s.toolStartSession(ctx, rawArgs)
	case "voice_propose":
		return s.toolPropose(ctx, rawArgs)
	case "voice_rewrite":
		return s.toolRewrite(ctx, rawArgs)
	case "voice_feedback":
		return s.toolFeedback(ctx, rawArgs)
	case "voice_score":
		return s.toolScore(ctx, rawArgs)
	case "voice_rules":
		return s.toolRules(ctx, rawArgs)
	case "voice_sync_profile":
		return s.toolSyncProfile(ctx, rawArgs)
	case "voice_reload":
		return s.toolReload(ctx, rawArgs)
	default:
		return nil, fmt.Errorf("unknown tool %q", name)
	}
}

func (s *Server) toolStatus(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		CheckAPI    *bool `json:"check_api"`
		CheckUpdate *bool `json:"check_update"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, err
	}
	checkAPI := true
	if args.CheckAPI != nil {
		checkAPI = *args.CheckAPI
	}
	checkUpdate := checkAPI
	if args.CheckUpdate != nil {
		checkUpdate = *args.CheckUpdate
	}

	eng := s.Engine
	binStatus := selfupdate.InspectBinary(s.BinaryID)
	out := map[string]any{
		"running_version": binStatus.RunningVersion,
		"binary_path":     binStatus.BinaryPath,
		"binary_version":  binStatus.BinaryVersion,
		"binary_changed":  binStatus.BinaryChanged,
		"restart_needed":  binStatus.RestartNeeded,
		"can_hot_reload":  selfupdate.CanReexec(),
		"voice_name":      eng.Profile.Name,
		"voice_root":      eng.Profile.RootDir,
		"profile_path":    eng.Profile.ProfilePath,
		"skill_path":      eng.Profile.SkillPath,
		"agent_path":      eng.Profile.AgentPath,
		"samples_count":   len(eng.Profile.Samples),
		"stats":           eng.Store.Stats(),
	}
	if checkUpdate {
		relCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		rel, err := s.latestReleaseFn(relCtx, selfupdate.RepoName())
		cancel()
		if err == nil {
			out["latest_release"] = rel.TagName
			out["release_url"] = rel.HTMLURL
			out["update_available"] = selfupdate.CompareVersions(binStatus.RunningVersion, rel.TagName) < 0
		} else {
			out["update_check_error"] = err.Error()
		}
	}
	if checkAPI {
		if creds, err := eng.Client.Credentials(ctx); err == nil {
			out["copilot_auth"] = map[string]any{"ok": true, "source": creds.Source, "mode": creds.Mode, "api_base": creds.BaseURL}
			if w, err := eng.Client.PickWriterModel(ctx, eng.WriterModel); err == nil {
				out["writer_model"] = w
				out["fast_model"] = eng.Client.PickFastModel(ctx, w)
			}
			out["decisions_model"] = eng.Client.DecisionModel(ctx)
			out["embedding_model"] = eng.Client.EmbeddingModel(ctx)
		} else {
			out["copilot_auth"] = map[string]any{"ok": false, "error": err.Error()}
		}
	}
	return out, nil
}

func (s *Server) toolReload(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		Upgrade bool `json:"upgrade"`
		Force   bool `json:"force"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, err
	}

	binStatus := selfupdate.InspectBinary(s.BinaryID)
	targetPath := binStatus.BinaryPath
	if targetPath == "" {
		return nil, errors.New("cannot determine voicetune executable path for reload")
	}

	out := map[string]any{
		"previous_version": s.Version,
		"binary_path":      targetPath,
		"upgraded":         false,
		"reloaded":         false,
	}

	if args.Upgrade {
		curVer := binStatus.BinaryVersion
		if curVer == "" {
			curVer = s.Version
		}
		upRes, err := s.upgradeFn(ctx, selfupdate.UpgradeOptions{
			Repo:           selfupdate.RepoName(),
			CurrentVersion: curVer,
			TargetPath:     targetPath,
			Force:          args.Force,
		})
		if err != nil {
			return nil, fmt.Errorf("upgrade failed: %w", err)
		}
		out["upgraded"] = upRes.Upgraded
		out["latest_release"] = upRes.LatestVersion
		if upRes.ReleaseURL != "" {
			out["release_url"] = upRes.ReleaseURL
		}
		binStatus = selfupdate.InspectBinary(s.BinaryID)
	}

	targetVersion := binStatus.BinaryVersion
	if targetVersion == "" {
		targetVersion = s.Version
	}
	out["target_version"] = targetVersion
	out["binary_changed"] = binStatus.BinaryChanged

	upgraded, _ := out["upgraded"].(bool)
	if !upgraded && !binStatus.BinaryChanged && !args.Force {
		out["message"] = fmt.Sprintf("Already running %s (binary on disk matches running process). Pass force=true to reload anyway.", s.Version)
		return out, nil
	}

	if s.canReexecFn == nil || !s.canReexecFn() {
		out["restart_needed"] = true
		out["message"] = fmt.Sprintf("Binary on disk is %s, but in-process reload is not supported on this OS; restart the MCP server to pick it up.", targetVersion)
		return out, nil
	}

	s.mu.Lock()
	preservedSessions := len(s.sessions)
	reexecArgs := append([]string(nil), s.ReexecArgs...)
	if len(reexecArgs) == 0 {
		reexecArgs = []string{"mcp"}
	}
	s.pendingReexec = &reexecPlan{
		BinaryPath: targetPath,
		Args:       reexecArgs,
	}
	s.mu.Unlock()

	out["reloaded"] = true
	out["preserved_sessions"] = preservedSessions
	out["message"] = fmt.Sprintf("Hot-swapping MCP process in-place (%s -> %s, preserving %d active session(s)).", s.Version, targetVersion, preservedSessions)
	return out, nil
}

func (s *Server) toolStartSession(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		Text         string `json:"text"`
		Unit         string `json:"unit"`
		OptionsCount int    `json:"options_count"`
		DocType      string `json:"doc_type"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, err
	}
	if strings.TrimSpace(args.Text) == "" {
		return nil, errors.New("text is required")
	}
	unitMode := voice.UnitParagraph
	if strings.EqualFold(args.Unit, "line") {
		unitMode = voice.UnitLine
	}
	if args.OptionsCount <= 0 {
		args.OptionsCount = 3
	}
	if args.OptionsCount > 5 {
		args.OptionsCount = 5
	}
	docType := strings.TrimSpace(args.DocType)
	if docType == "" {
		docType = voice.DetectDocType(args.Text)
	}
	units := voice.SplitUnits(args.Text, unitMode)
	if len(units) == 0 {
		return nil, errors.New("text produced no draftable units")
	}

	sess := &draftSession{
		ID:           randomID("vt_"),
		DocType:      docType,
		UnitMode:     unitMode,
		OptionsCount: args.OptionsCount,
		Units:        units,
		Accepted:     make([]string, len(units)),
		HasAccepted:  make([]bool, len(units)),
	}
	s.putSession(sess)

	return s.proposeCurrentUnit(ctx, sess, "")
}

func (s *Server) toolPropose(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		SessionID       string   `json:"session_id"`
		Idea            string   `json:"idea"`
		Unit            string   `json:"unit"`
		OptionsCount    int      `json:"options_count"`
		DocType         string   `json:"doc_type"`
		ExtraGuidance   string   `json:"extra_guidance"`
		PriorAccepted   []string `json:"prior_accepted"`
		UpcomingContext []string `json:"upcoming_context"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, err
	}

	if args.SessionID != "" {
		sess, ok := s.getSession(args.SessionID)
		if !ok {
			return nil, fmt.Errorf("session %q not found", args.SessionID)
		}
		if args.OptionsCount > 0 {
			sess.OptionsCount = min(5, args.OptionsCount)
		}
		if args.Unit != "" {
			if err := switchSessionUnit(sess, args.Unit); err != nil {
				return nil, err
			}
		}
		return s.proposeCurrentUnit(ctx, sess, args.ExtraGuidance)
	}

	if strings.TrimSpace(args.Idea) == "" {
		return nil, errors.New("either session_id or idea is required")
	}
	unitMode := voice.UnitParagraph
	if strings.EqualFold(args.Unit, "line") {
		unitMode = voice.UnitLine
	}
	if args.OptionsCount <= 0 {
		args.OptionsCount = 3
	}
	if args.OptionsCount > 5 {
		args.OptionsCount = 5
	}
	return s.Engine.Propose(ctx, engine.ProposeRequest{
		Idea:            args.Idea,
		DocType:         args.DocType,
		UnitMode:        unitMode,
		OptionsCount:    args.OptionsCount,
		PriorAccepted:   args.PriorAccepted,
		UpcomingContext: args.UpcomingContext,
		ExtraGuidance:   args.ExtraGuidance,
	})
}

func (s *Server) toolRewrite(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		Source            string   `json:"source"`
		DocType           string   `json:"doc_type"`
		Purpose           string   `json:"purpose"`
		Audience          string   `json:"audience"`
		BackgroundContext string   `json:"background_context"`
		Preserve          []string `json:"preserve"`
		Constraints       []string `json:"constraints"`
		Length            string   `json:"length"`
		Format            string   `json:"format"`
		OptionsCount      int      `json:"options_count"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, err
	}
	return s.Engine.Rewrite(ctx, engine.RewriteRequest{
		Source:            args.Source,
		DocType:           args.DocType,
		Purpose:           args.Purpose,
		Audience:          args.Audience,
		BackgroundContext: args.BackgroundContext,
		Preserve:          args.Preserve,
		Constraints:       args.Constraints,
		Length:            args.Length,
		Format:            args.Format,
		OptionsCount:      args.OptionsCount,
	})
}

func parseLearnMode(s string) (engine.LearnMode, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "auto":
		return engine.LearnModeAuto, nil
	case "skip", "content", "none":
		return engine.LearnModeSkip, nil
	case "force", "learn":
		return engine.LearnModeForce, nil
	default:
		return "", fmt.Errorf("invalid learn_mode %q (use auto, skip, or force)", s)
	}
}

func (s *Server) toolFeedback(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		SessionID      string   `json:"session_id"`
		Action         string   `json:"action"` // accept, edit, custom, clarify, revise, more, keep, skip, back, status
		SelectedOption int      `json:"selected_option"`
		Feedback       string   `json:"feedback"`
		EditedText     string   `json:"edited_text"`
		CustomText     string   `json:"custom_text"`
		ProposedText   string   `json:"proposed_text"`
		RejectedTexts  []string `json:"rejected_texts"`
		DocType        string   `json:"doc_type"`
		Unit           string   `json:"unit"`
		OptionsCount   int      `json:"options_count"`
		LearnMode      string   `json:"learn_mode"`
		PendingEditID  string   `json:"pending_edit_id"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, err
	}
	if strings.TrimSpace(args.EditedText) == "" && strings.TrimSpace(args.CustomText) != "" {
		args.EditedText = args.CustomText
	}
	learnMode, err := parseLearnMode(args.LearnMode)
	if err != nil {
		return nil, err
	}

	// Resolve a previously paused high-divergence edit clarification (works with or without session_id).
	if strings.EqualFold(strings.TrimSpace(args.Action), "clarify") || strings.TrimSpace(args.PendingEditID) != "" {
		peID := strings.TrimSpace(args.PendingEditID)
		if peID == "" {
			return nil, errors.New("pending_edit_id is required for action=clarify")
		}
		pe, ok := s.popPendingEdit(peID)
		if !ok {
			return nil, fmt.Errorf("pending_edit_id %q not found or already resolved", peID)
		}
		if learnMode == engine.LearnModeSkip || (args.LearnMode == "" && strings.TrimSpace(args.Feedback) == "") {
			return map[string]any{
				"pending_edit_id": peID,
				"learned":         engine.LearnResult{SkippedLearning: true},
				"stats":           s.Engine.Store.Stats(),
			}, nil
		}
		lr, err := s.Engine.LearnFromEditWithMode(ctx, pe.Proposed, pe.Edited, pe.DocType, args.Feedback, engine.LearnModeForce)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"pending_edit_id": peID,
			"learned":         lr,
			"stats":           s.Engine.Store.Stats(),
		}, nil
	}

	// Standalone feedback (outside a session).
	if args.SessionID == "" {
		if strings.TrimSpace(args.EditedText) != "" && strings.TrimSpace(args.ProposedText) != "" {
			lr, err := s.Engine.LearnFromEditWithMode(ctx, args.ProposedText, args.EditedText, args.DocType, args.Feedback, learnMode)
			if err != nil {
				return nil, err
			}
			_ = s.Engine.Store.RecordEvent(voice.UnitEvent{
				DocType:        args.DocType,
				UnitMode:       args.Unit,
				Rounds:         1,
				FirstTryAccept: false,
				EditRatio:      voice.WordEditRatio(args.ProposedText, args.EditedText),
			})
			out := map[string]any{"learned": lr, "stats": s.Engine.Store.Stats()}
			if lr.NeedsClarification {
				out["pending_edit_id"] = s.putPendingEdit(pendingEdit{
					Proposed: args.ProposedText,
					Edited:   args.EditedText,
					DocType:  args.DocType,
				})
			}
			return out, nil
		}
		if strings.TrimSpace(args.ProposedText) != "" && (len(args.RejectedTexts) > 0 || strings.EqualFold(strings.TrimSpace(args.Action), "accept")) {
			var lr engine.LearnResult
			if len(args.RejectedTexts) > 0 {
				var err error
				lr, err = s.Engine.LearnFromChoice(ctx, args.ProposedText, args.RejectedTexts, args.DocType)
				if err != nil {
					return nil, err
				}
			}
			if fb := strings.TrimSpace(args.Feedback); fb != "" {
				if fbRes, err := s.Engine.LearnFromFeedback(ctx, fb, args.DocType, args.ProposedText); err == nil {
					lr = mergeLearnResults(lr, fbRes)
				}
			}
			rank := args.SelectedOption
			if rank <= 0 {
				rank = 1
			}
			_ = s.Engine.Store.RecordEvent(voice.UnitEvent{
				DocType:        args.DocType,
				UnitMode:       args.Unit,
				Rounds:         1,
				FirstTryAccept: rank == 1 && len(args.RejectedTexts) == 0,
				PickedRank:     rank,
			})
			return map[string]any{"learned": lr, "stats": s.Engine.Store.Stats()}, nil
		}
		if strings.TrimSpace(args.Feedback) == "" {
			return nil, errors.New("provide session_id, feedback, proposed_text+edited_text, or proposed_text+rejected_texts/action=accept")
		}
		lr, err := s.Engine.LearnFromFeedback(ctx, args.Feedback, args.DocType, args.ProposedText)
		if err != nil {
			return nil, err
		}
		return map[string]any{"learned": lr, "stats": s.Engine.Store.Stats()}, nil
	}

	sess, ok := s.getSession(args.SessionID)
	if !ok {
		return nil, fmt.Errorf("session %q not found", args.SessionID)
	}

	action := strings.ToLower(strings.TrimSpace(args.Action))
	if action == "" {
		switch {
		case strings.TrimSpace(args.EditedText) != "":
			action = "edit"
		case strings.TrimSpace(args.Feedback) != "":
			action = "revise"
		default:
			action = "accept"
		}
	}

	if action == "status" {
		return s.sessionStatus(sess), nil
	}

	if action == "back" {
		target := sess.CurrentIndex - 1
		for target >= 0 && sess.Units[target].IsFixed {
			target--
		}
		if target < 0 {
			return nil, errors.New("already on the first unit")
		}
		sess.CurrentIndex = target
		sess.HasAccepted[target] = false
		sess.Accepted[target] = ""
		sess.CurrentRounds = 0
		sess.FeedbackNotes = nil
		sess.RejectedDrafts = nil
		sess.LastOptions = nil
		if args.OptionsCount > 0 {
			sess.OptionsCount = min(5, args.OptionsCount)
		}
		if args.Unit != "" {
			if err := switchSessionUnit(sess, args.Unit); err != nil {
				return nil, err
			}
		}
		return s.proposeCurrentUnit(ctx, sess, "")
	}

	if sess.CurrentIndex >= len(sess.Units) {
		return nil, fmt.Errorf("session %q is already complete (use action=status to read final_text or action=back to revisit the last unit)", sess.ID)
	}

	if args.OptionsCount > 0 {
		sess.OptionsCount = min(5, args.OptionsCount)
	}
	if args.Unit != "" {
		if err := switchSessionUnit(sess, args.Unit); err != nil {
			return nil, err
		}
	}

	var learnRes engine.LearnResult
	pendingEditID := ""
	switch action {
	case "accept":
		idx := args.SelectedOption
		if idx <= 0 {
			idx = 1
		}
		if idx > len(sess.LastOptions) {
			return nil, fmt.Errorf("selected_option %d out of range (1-%d)", idx, len(sess.LastOptions))
		}
		picked := sess.LastOptions[idx-1]
		sess.Accepted[sess.CurrentIndex] = picked.Text
		sess.HasAccepted[sess.CurrentIndex] = true
		if idx > 1 {
			var rej []string
			for k, o := range sess.LastOptions {
				if k != idx-1 {
					rej = append(rej, o.Text)
				}
			}
			learnRes, _ = s.Engine.LearnFromChoice(ctx, picked.Text, rej, sess.DocType)
		}
		// Honor accompanying feedback even when accepting an option.
		if fb := strings.TrimSpace(args.Feedback); fb != "" {
			if fbRes, err := s.Engine.LearnFromFeedback(ctx, fb, sess.DocType, picked.Text); err == nil {
				learnRes = mergeLearnResults(learnRes, fbRes)
			}
		}
		_ = s.Engine.Store.RecordEvent(voice.UnitEvent{
			DocType:        sess.DocType,
			UnitMode:       string(sess.UnitMode),
			Rounds:         max(1, sess.CurrentRounds),
			FirstTryAccept: sess.CurrentRounds <= 1 && idx == 1,
			PickedRank:     idx,
			DecisionScore:  picked.DecisionScore,
		})
		sess.advance()

	case "edit", "custom", "own":
		edited := strings.TrimSpace(args.EditedText)
		if edited == "" {
			return nil, errors.New("edited_text (or custom_text) is required for action=edit/custom")
		}
		base := ""
		baseScore := 0.0
		if len(sess.LastOptions) > 0 {
			optIdx := args.SelectedOption
			if optIdx <= 0 || optIdx > len(sess.LastOptions) {
				optIdx = 1
			}
			base = sess.LastOptions[optIdx-1].Text
			baseScore = sess.LastOptions[optIdx-1].DecisionScore
		}
		sess.Accepted[sess.CurrentIndex] = edited
		sess.HasAccepted[sess.CurrentIndex] = true
		learnRes, _ = s.Engine.LearnFromEditWithMode(ctx, base, edited, sess.DocType, args.Feedback, learnMode)
		if learnRes.NeedsClarification {
			pendingEditID = s.putPendingEdit(pendingEdit{
				Proposed: base,
				Edited:   edited,
				DocType:  sess.DocType,
			})
		}
		_ = s.Engine.Store.RecordEvent(voice.UnitEvent{
			DocType:        sess.DocType,
			UnitMode:       string(sess.UnitMode),
			Rounds:         max(1, sess.CurrentRounds),
			FirstTryAccept: false,
			PickedRank:     0,
			EditRatio:      voice.WordEditRatio(base, edited),
			DecisionScore:  baseScore,
		})
		sess.advance()

	case "keep":
		orig := sess.Units[sess.CurrentIndex].Original
		sess.Accepted[sess.CurrentIndex] = orig
		sess.HasAccepted[sess.CurrentIndex] = true
		base := ""
		baseScore := 0.0
		if len(sess.LastOptions) > 0 {
			base = sess.LastOptions[0].Text
			baseScore = sess.LastOptions[0].DecisionScore
			learnRes, _ = s.Engine.LearnFromEditWithMode(ctx, base, orig, sess.DocType, args.Feedback, learnMode)
			if learnRes.NeedsClarification {
				pendingEditID = s.putPendingEdit(pendingEdit{
					Proposed: base,
					Edited:   orig,
					DocType:  sess.DocType,
				})
			}
		}
		_ = s.Engine.Store.RecordEvent(voice.UnitEvent{
			DocType:        sess.DocType,
			UnitMode:       string(sess.UnitMode),
			Rounds:         max(1, sess.CurrentRounds),
			FirstTryAccept: false,
			PickedRank:     0,
			EditRatio:      voice.WordEditRatio(base, orig),
			DecisionScore:  baseScore,
		})
		sess.advance()

	case "skip":
		sess.Accepted[sess.CurrentIndex] = ""
		sess.HasAccepted[sess.CurrentIndex] = false
		_ = s.Engine.Store.RecordEvent(voice.UnitEvent{
			DocType:        sess.DocType,
			UnitMode:       string(sess.UnitMode),
			Rounds:         max(1, sess.CurrentRounds),
			FirstTryAccept: false,
			PickedRank:     0,
		})
		sess.advance()

	case "revise", "reject", "more":
		for _, o := range sess.LastOptions {
			sess.RejectedDrafts = append(sess.RejectedDrafts, o.Text)
		}
		if strings.TrimSpace(args.Feedback) != "" {
			sess.FeedbackNotes = append(sess.FeedbackNotes, strings.TrimSpace(args.Feedback))
			base := ""
			if len(sess.LastOptions) > 0 {
				base = sess.LastOptions[0].Text
			}
			learnRes, _ = s.Engine.LearnFromFeedback(ctx, args.Feedback, sess.DocType, base)
		}
		next, err := s.proposeCurrentUnit(ctx, sess, "")
		if err != nil {
			return nil, err
		}
		next["learned"] = learnRes
		return next, nil

	default:
		return nil, fmt.Errorf("unknown action %q (use accept, edit, revise, more, keep, skip, back, status)", action)
	}

	// Advance past any fixed code blocks.
	for sess.CurrentIndex < len(sess.Units) && sess.Units[sess.CurrentIndex].IsFixed {
		sess.Accepted[sess.CurrentIndex] = sess.Units[sess.CurrentIndex].Original
		sess.HasAccepted[sess.CurrentIndex] = true
		sess.CurrentIndex++
	}

	if sess.CurrentIndex >= len(sess.Units) {
		s.saveSession(sess)
		out := map[string]any{
			"session_id": sess.ID,
			"done":       true,
			"learned":    learnRes,
			"final_text": voice.JoinByParagraph(sess.Units, sess.Accepted, sess.HasAccepted, sess.UnitMode),
			"stats":      s.Engine.Store.Stats(),
		}
		if pendingEditID != "" {
			out["pending_edit_id"] = pendingEditID
		}
		return out, nil
	}

	next, err := s.proposeCurrentUnit(ctx, sess, "")
	if err != nil {
		return nil, err
	}
	next["learned"] = learnRes
	if pendingEditID != "" {
		next["pending_edit_id"] = pendingEditID
	}
	return next, nil
}

func (s *Server) sessionStatus(sess *draftSession) map[string]any {
	done := sess.CurrentIndex >= len(sess.Units)
	out := map[string]any{
		"session_id":    sess.ID,
		"done":          done,
		"unit_index":    min(sess.CurrentIndex+1, len(sess.Units)),
		"total_units":   len(sess.Units),
		"unit_mode":     sess.UnitMode,
		"options_count": sess.OptionsCount,
		"doc_type":      sess.DocType,
		"accepted_text": voice.JoinByParagraph(sess.Units, sess.Accepted, sess.HasAccepted, sess.UnitMode),
		"round":         sess.CurrentRounds,
	}
	if done {
		out["final_text"] = out["accepted_text"]
	} else {
		out["source_idea"] = sess.Units[sess.CurrentIndex].Original
		out["options"] = sess.LastOptions
	}
	return out
}

func switchSessionUnit(sess *draftSession, target string) error {
	var mode voice.UnitMode
	switch strings.ToLower(strings.TrimSpace(target)) {
	case "paragraph", "paragraphs", "p":
		mode = voice.UnitParagraph
	case "line", "lines", "l":
		mode = voice.UnitLine
	default:
		return fmt.Errorf("invalid unit %q (use paragraph or line)", target)
	}
	if mode == sess.UnitMode {
		return nil
	}
	sess.UnitMode = mode
	if sess.CurrentIndex < len(sess.Units) {
		tail := voice.ConvertUnits(sess.Units[sess.CurrentIndex:], mode)
		sess.Units = append(sess.Units[:sess.CurrentIndex], tail...)
		newAcc := make([]string, len(sess.Units))
		newHas := make([]bool, len(sess.Units))
		copy(newAcc, sess.Accepted[:sess.CurrentIndex])
		copy(newHas, sess.HasAccepted[:sess.CurrentIndex])
		sess.Accepted = newAcc
		sess.HasAccepted = newHas
		sess.CurrentRounds = 0
		sess.FeedbackNotes = nil
		sess.RejectedDrafts = nil
		sess.LastOptions = nil
	}
	return nil
}

func mergeLearnResults(a, b engine.LearnResult) engine.LearnResult {
	a.AddedRules = append(a.AddedRules, b.AddedRules...)
	a.ReinforcedRules = append(a.ReinforcedRules, b.ReinforcedRules...)
	a.AvoidedPhrases = append(a.AvoidedPhrases, b.AvoidedPhrases...)
	a.SavedGoldenPair = a.SavedGoldenPair || b.SavedGoldenPair
	return a
}

func (s *Server) proposeCurrentUnit(ctx context.Context, sess *draftSession, extraGuidance string) (map[string]any, error) {
	for sess.CurrentIndex < len(sess.Units) && sess.Units[sess.CurrentIndex].IsFixed {
		sess.Accepted[sess.CurrentIndex] = sess.Units[sess.CurrentIndex].Original
		sess.HasAccepted[sess.CurrentIndex] = true
		sess.CurrentIndex++
	}
	if sess.CurrentIndex >= len(sess.Units) {
		s.saveSession(sess)
		return map[string]any{
			"session_id": sess.ID,
			"done":       true,
			"final_text": voice.JoinByParagraph(sess.Units, sess.Accepted, sess.HasAccepted, sess.UnitMode),
		}, nil
	}

	var prior []string
	for k := 0; k < sess.CurrentIndex; k++ {
		if sess.HasAccepted[k] && strings.TrimSpace(sess.Accepted[k]) != "" {
			prior = append(prior, sess.Accepted[k])
		}
	}
	var upcoming []string
	for k := sess.CurrentIndex + 1; k < len(sess.Units) && len(upcoming) < 3; k++ {
		if t := strings.TrimSpace(sess.Units[k].Original); t != "" {
			upcoming = append(upcoming, t)
		}
	}

	sess.CurrentRounds++
	res, err := s.Engine.Propose(ctx, engine.ProposeRequest{
		Idea:            sess.Units[sess.CurrentIndex].Original,
		DocType:         sess.DocType,
		UnitMode:        sess.UnitMode,
		OptionsCount:    sess.OptionsCount,
		PriorAccepted:   prior,
		UpcomingContext: upcoming,
		FeedbackNotes:   sess.FeedbackNotes,
		RejectedDrafts:  sess.RejectedDrafts,
		ExtraGuidance:   extraGuidance,
	})
	if err != nil {
		return nil, err
	}
	sess.LastOptions = res.Options
	s.saveSession(sess)

	return map[string]any{
		"session_id":   sess.ID,
		"done":         false,
		"unit_index":   sess.CurrentIndex + 1,
		"total_units":  len(sess.Units),
		"unit_mode":    sess.UnitMode,
		"doc_type":     sess.DocType,
		"source_idea":  sess.Units[sess.CurrentIndex].Original,
		"round":        sess.CurrentRounds,
		"writer_model": res.WriterModel,
		"scorer_model": res.ScorerModel,
		"options":      res.Options,
	}, nil
}

func (s *Server) toolScore(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		Text    string `json:"text"`
		DocType string `json:"doc_type"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, err
	}
	return s.Engine.ScoreText(ctx, args.Text, args.DocType, nil)
}

func (s *Server) toolRules(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		Action  string `json:"action"` // list, add, remove, remove_phrase, clear
		Text    string `json:"text"`
		DocType string `json:"doc_type"`
		RuleID  string `json:"rule_id"`
		Phrase  string `json:"phrase"`
		Raw     bool   `json:"raw"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, err
	}
	action := strings.ToLower(strings.TrimSpace(args.Action))
	if action == "" {
		action = "list"
	}
	switch action {
	case "list":
		snap := s.Engine.Store.Snapshot()
		return map[string]any{
			"voice":            s.Engine.Profile.Name,
			"rules":            snap.Rules,
			"rejected_phrases": snap.RejectedPhrases,
			"golden_pairs":     len(snap.GoldenPairs),
		}, nil
	case "add":
		if strings.TrimSpace(args.Text) == "" {
			return nil, errors.New("text is required for action=add")
		}
		if args.Raw {
			r, added, err := s.Engine.Store.AddRule(args.Text, args.DocType, "manual")
			if err != nil {
				return nil, err
			}
			return map[string]any{"rule": r, "added": added}, nil
		}
		lr, err := s.Engine.LearnFromFeedback(ctx, args.Text, args.DocType, "")
		if err != nil {
			return nil, err
		}
		return lr, nil
	case "remove":
		ok, err := s.Engine.Store.RemoveRule(args.RuleID)
		if err != nil {
			return nil, err
		}
		return map[string]any{"removed": ok, "rule_id": args.RuleID}, nil
	case "remove_phrase":
		if strings.TrimSpace(args.Phrase) == "" {
			return nil, errors.New("phrase is required for action=remove_phrase")
		}
		ok, err := s.Engine.Store.RemoveRejectedPhrase(args.Phrase)
		if err != nil {
			return nil, err
		}
		return map[string]any{"removed": ok, "phrase": args.Phrase}, nil
	case "clear":
		if err := s.Engine.Store.ClearRules(false); err != nil {
			return nil, err
		}
		return map[string]any{"cleared": true}, nil
	default:
		return nil, fmt.Errorf("unknown action %q (use list, add, remove, remove_phrase, clear)", action)
	}
}

type leanSyncChange struct {
	Target    string `json:"target"`
	Path      string `json:"path"`
	Reason    string `json:"reason"`
	Diff      string `json:"diff"`
	IsNewFile bool   `json:"is_new_file,omitempty"`
}

func leanPlanPayload(planID string, plan engine.SyncPlan) map[string]any {
	changes := make([]leanSyncChange, 0, len(plan.Changes))
	for _, c := range plan.Changes {
		changes = append(changes, leanSyncChange{
			Target:    c.Target,
			Path:      c.Path,
			Reason:    c.Reason,
			Diff:      c.Diff,
			IsNewFile: c.IsNewFile,
		})
	}
	return map[string]any{
		"plan_id":          planID,
		"voice_name":       plan.VoiceName,
		"voice_root":       plan.VoiceRoot,
		"rules_considered": plan.RulesConsidered,
		"pairs_considered": plan.PairsConsidered,
		"summary":          plan.Summary,
		"changes":          changes,
	}
}

func (s *Server) toolSyncProfile(ctx context.Context, rawArgs json.RawMessage) (any, error) {
	var args struct {
		Apply         bool   `json:"apply"`
		PlanID        string `json:"plan_id"`
		SampleName    string `json:"sample_name"`
		SampleContent string `json:"sample_content"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, err
	}

	// Fast path: apply a previously previewed plan without re-calling the LLM.
	if args.Apply && strings.TrimSpace(args.PlanID) != "" {
		plan, ok := s.popSyncPlan(strings.TrimSpace(args.PlanID))
		if !ok {
			return nil, fmt.Errorf("sync plan %q not found or already applied (run with apply=false first to generate a fresh plan_id)", args.PlanID)
		}
		written, err := engine.ApplySync(plan)
		if err != nil {
			return nil, err
		}
		if err := s.Engine.ReloadProfile(); err != nil {
			return nil, fmt.Errorf("sync files written, but profile reload failed: %w", err)
		}
		return map[string]any{
			"plan_id":       args.PlanID,
			"applied":       true,
			"written_files": written,
			"summary":       plan.Summary,
		}, nil
	}

	plan, err := s.Engine.PlanSync(ctx, engine.SyncOptions{
		IncludeSample: strings.TrimSpace(args.SampleContent) != "",
		SampleName:    args.SampleName,
		SampleContent: args.SampleContent,
	})
	if err != nil {
		return nil, err
	}

	if args.Apply {
		written := []string{}
		if len(plan.Changes) > 0 {
			written, err = engine.ApplySync(plan)
			if err != nil {
				return nil, err
			}
			if err := s.Engine.ReloadProfile(); err != nil {
				return nil, fmt.Errorf("sync files written, but profile reload failed: %w", err)
			}
		}
		return map[string]any{
			"plan":          leanPlanPayload("", plan),
			"applied":       len(written) > 0,
			"written_files": written,
		}, nil
	}

	planID := ""
	if len(plan.Changes) > 0 {
		planID = s.putSyncPlan(plan)
	}
	return map[string]any{
		"plan_id": planID,
		"plan":    leanPlanPayload(planID, plan),
		"applied": false,
	}, nil
}

func (s *Server) putSession(sess *draftSession) {
	s.mu.Lock()
	if _, exists := s.sessions[sess.ID]; !exists {
		if len(s.sessionOrder) >= maxSessions {
			evict := s.sessionOrder[0]
			s.sessionOrder = s.sessionOrder[1:]
			delete(s.sessions, evict)
		}
		s.sessionOrder = append(s.sessionOrder, sess.ID)
	}
	s.sessions[sess.ID] = sess
	s.saveSessionDisk(sess)
	stateDir := s.StateDir
	s.mu.Unlock()
	if stateDir != "" {
		pruneStateDir(filepath.Join(stateDir, "sessions"))
		pruneStateDir(filepath.Join(stateDir, "pending_edits"))
		pruneStateDir(filepath.Join(stateDir, "sync_plans"))
	}
}

func (s *Server) saveSession(sess *draftSession) {
	if sess == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saveSessionDisk(sess)
}

func (s *Server) getSession(id string) (*draftSession, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sess, ok := s.sessions[id]; ok {
		return sess, true
	}
	sess, ok := s.loadSessionDisk(id)
	if !ok {
		return nil, false
	}
	if len(s.sessionOrder) >= maxSessions {
		evict := s.sessionOrder[0]
		s.sessionOrder = s.sessionOrder[1:]
		delete(s.sessions, evict)
	}
	s.sessionOrder = append(s.sessionOrder, sess.ID)
	s.sessions[sess.ID] = sess
	return sess, true
}

func (s *Server) putSyncPlan(plan engine.SyncPlan) string {
	id := randomID("sync_")
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.syncOrder) >= maxSyncPlans {
		evict := s.syncOrder[0]
		s.syncOrder = s.syncOrder[1:]
		delete(s.syncPlans, evict)
	}
	s.syncOrder = append(s.syncOrder, id)
	s.syncPlans[id] = plan
	s.saveSyncPlanDisk(id, plan)
	return id
}

func (s *Server) popSyncPlan(id string) (engine.SyncPlan, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if plan, ok := s.syncPlans[id]; ok {
		delete(s.syncPlans, id)
		s.deleteSyncPlanDisk(id)
		return plan, true
	}
	return s.popSyncPlanDisk(id)
}

func (s *Server) putPendingEdit(pe pendingEdit) string {
	id := randomID("pe_")
	pe.ID = id
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pendingOrder) >= maxPendingEdits {
		evict := s.pendingOrder[0]
		s.pendingOrder = s.pendingOrder[1:]
		delete(s.pendingEdits, evict)
	}
	s.pendingOrder = append(s.pendingOrder, id)
	s.pendingEdits[id] = pe
	s.savePendingEditDisk(pe)
	return id
}

func (s *Server) popPendingEdit(id string) (pendingEdit, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if pe, ok := s.pendingEdits[id]; ok {
		delete(s.pendingEdits, id)
		s.deletePendingEditDisk(id)
		return pe, true
	}
	return s.popPendingEditDisk(id)
}

func (s *Server) takePendingReexec() *reexecPlan {
	s.mu.Lock()
	defer s.mu.Unlock()
	plan := s.pendingReexec
	s.pendingReexec = nil
	return plan
}

func (s *Server) writeHandoff(framed bool) (string, error) {
	s.mu.Lock()
	st := handoffState{
		Framed:       framed,
		Sessions:     s.sessions,
		SessionOrder: s.sessionOrder,
		SyncPlans:    s.syncPlans,
		SyncOrder:    s.syncOrder,
		PendingEdits: s.pendingEdits,
		PendingOrder: s.pendingOrder,
	}
	raw, err := json.Marshal(st)
	s.mu.Unlock()
	if err != nil {
		return "", err
	}
	f, err := os.CreateTemp("", "voicetune-mcp-handoff-*.json")
	if err != nil {
		return "", err
	}
	path := f.Name()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", err
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return path, nil
}

func (s *Server) restoreHandoff(path string) (bool, bool) {
	defer func() { _ = os.Remove(path) }()
	raw, err := os.ReadFile(path)
	if err != nil {
		return false, false
	}
	var st handoffState
	if err := json.Unmarshal(raw, &st); err != nil {
		return false, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if st.Sessions != nil {
		s.sessions = st.Sessions
		for _, sess := range s.sessions {
			s.saveSessionDisk(sess)
		}
	}
	if st.SessionOrder != nil {
		s.sessionOrder = st.SessionOrder
	}
	if st.SyncPlans != nil {
		s.syncPlans = st.SyncPlans
		for id, plan := range s.syncPlans {
			s.saveSyncPlanDisk(id, plan)
		}
	}
	if st.SyncOrder != nil {
		s.syncOrder = st.SyncOrder
	}
	if st.PendingEdits != nil {
		s.pendingEdits = st.PendingEdits
		for _, pe := range s.pendingEdits {
			s.savePendingEditDisk(pe)
		}
	}
	if st.PendingOrder != nil {
		s.pendingOrder = st.PendingOrder
	}
	return st.Framed, true
}

func (ds *draftSession) advance() {
	ds.CurrentIndex++
	ds.CurrentRounds = 0
	ds.FeedbackNotes = nil
	ds.RejectedDrafts = nil
	ds.LastOptions = nil
}

func randomID(prefix string) string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return prefix + hex.EncodeToString(b[:])
}

// readMessage supports both newline-delimited JSON-RPC and HTTP-style header framing
// (regardless of whether Content-Type or Content-Length appears first).
func readMessage(r *bufio.Reader) ([]byte, bool, error) {
	for {
		line, err := r.ReadString('\n')
		if err != nil && len(line) == 0 {
			return nil, false, err
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			if err != nil {
				return nil, false, err
			}
			continue
		}
		// Newline-delimited JSON-RPC starts with '{' or '['.
		if trimmed[0] == '{' || trimmed[0] == '[' {
			return []byte(trimmed), false, nil
		}
		// Header-framed LSP/MCP message: collect headers until blank line.
		contentLength := -1
		parseHeader := func(hdr string) error {
			colon := strings.IndexByte(hdr, ':')
			if colon <= 0 {
				return nil
			}
			key := strings.ToLower(strings.TrimSpace(hdr[:colon]))
			val := strings.TrimSpace(hdr[colon+1:])
			if key == "content-length" {
				n, convErr := strconv.Atoi(val)
				if convErr != nil || n < 0 {
					return fmt.Errorf("invalid Content-Length: %q", val)
				}
				contentLength = n
			}
			return nil
		}
		if hdrErr := parseHeader(trimmed); hdrErr != nil {
			return nil, true, hdrErr
		}
		for {
			hdr, hdrErr := r.ReadString('\n')
			if hdrErr != nil {
				return nil, true, hdrErr
			}
			if strings.TrimSpace(hdr) == "" {
				break
			}
			if pErr := parseHeader(strings.TrimSpace(hdr)); pErr != nil {
				return nil, true, pErr
			}
		}
		if contentLength < 0 {
			return nil, true, errors.New("missing Content-Length header")
		}
		buf := make([]byte, contentLength)
		if _, readErr := io.ReadFull(r, buf); readErr != nil {
			return nil, true, readErr
		}
		return buf, true, nil
	}
}

func formatLearnSummary(v any, pendingEditID string) string {
	lr, ok := v.(engine.LearnResult)
	if !ok {
		return ""
	}
	if lr.NeedsClarification {
		if pendingEditID != "" {
			return fmt.Sprintf("Clarification needed (pending_edit_id: %s): %s Ask the user if this was content-only (call voice_feedback with action=\"clarify\", pending_edit_id=%q, learn_mode=\"skip\") or a style preference (call voice_feedback with action=\"clarify\", pending_edit_id=%q, feedback=\"<reason>\").",
				pendingEditID, lr.ClarificationPrompt, pendingEditID, pendingEditID)
		}
		return "Clarification needed: " + lr.ClarificationPrompt
	}
	if lr.SkippedLearning {
		return "Learning skipped (content-only change)."
	}
	var parts []string
	if len(lr.AddedRules) > 0 {
		texts := make([]string, 0, len(lr.AddedRules))
		for _, r := range lr.AddedRules {
			texts = append(texts, fmt.Sprintf("%q", r.Text))
		}
		parts = append(parts, fmt.Sprintf("+%d rule(s): %s", len(lr.AddedRules), strings.Join(texts, "; ")))
	}
	if len(lr.ReinforcedRules) > 0 {
		texts := make([]string, 0, len(lr.ReinforcedRules))
		for _, r := range lr.ReinforcedRules {
			texts = append(texts, fmt.Sprintf("%q", r.Text))
		}
		parts = append(parts, fmt.Sprintf("reinforced %d rule(s): %s", len(lr.ReinforcedRules), strings.Join(texts, "; ")))
	}
	if len(lr.AvoidedPhrases) > 0 {
		parts = append(parts, fmt.Sprintf("avoid: %s", strings.Join(lr.AvoidedPhrases, ", ")))
	}
	if lr.SavedGoldenPair {
		parts = append(parts, "saved golden edit pair")
	}
	if len(parts) == 0 {
		return ""
	}
	return "Learned: " + strings.Join(parts, " · ")
}

func summarizeToolResult(name string, result any) string {
	if m, ok := result.(map[string]any); ok {
		switch name {
		case "voice_start_session", "voice_feedback":
			peID, _ := m["pending_edit_id"].(string)
			learnedLine := formatLearnSummary(m["learned"], peID)
			if done, _ := m["done"].(bool); done {
				ft, _ := m["final_text"].(string)
				sid, _ := m["session_id"].(string)
				if learnedLine != "" {
					return fmt.Sprintf("Session %s complete.\n%s\n\n%s", sid, learnedLine, ft)
				}
				return fmt.Sprintf("Session %s complete.\n\n%s", sid, ft)
			}
			if opts, ok := m["options"].([]engine.Candidate); ok && len(opts) > 0 {
				var b strings.Builder
				if learnedLine != "" {
					fmt.Fprintf(&b, "%s\n", learnedLine)
				}
				fmt.Fprintf(&b, "Session %v · unit %v/%v (%v, %v)\n",
					m["session_id"], m["unit_index"], m["total_units"], m["unit_mode"], m["doc_type"])
				for i, o := range opts {
					fmt.Fprintf(&b, "[%d] (%d%%) %s\n", i+1, o.Score, o.Text)
				}
				return strings.TrimSpace(b.String())
			}
			if learnedLine != "" {
				return learnedLine
			}
		case "voice_reload":
			if msg, _ := m["message"].(string); msg != "" {
				return msg
			}
		case "voice_sync_profile":
			if applied, _ := m["applied"].(bool); applied {
				if files, ok := m["written_files"].([]string); ok {
					return fmt.Sprintf("Applied sync updates to %d file(s): %s", len(files), strings.Join(files, ", "))
				}
			}
			if pid, _ := m["plan_id"].(string); pid != "" {
				if planMap, ok := m["plan"].(map[string]any); ok {
					if changes, ok := planMap["changes"].([]leanSyncChange); ok {
						var b strings.Builder
						fmt.Fprintf(&b, "Sync preview ready (plan_id: %s, %d file(s)). Call voice_sync_profile with apply=true and plan_id=%q to apply.\n", pid, len(changes), pid)
						for _, c := range changes {
							fmt.Fprintf(&b, "\n[%s] %s: %s\n%s\n", c.Target, c.Path, c.Reason, c.Diff)
						}
						return strings.TrimSpace(b.String())
					}
				}
			}
		}
	}
	if resp, ok := result.(engine.ProposeResult); ok {
		var b strings.Builder
		fmt.Fprintf(&b, "Proposed %d option(s) via %s (scorer: %s):\n", len(resp.Options), resp.WriterModel, resp.ScorerModel)
		for i, o := range resp.Options {
			fmt.Fprintf(&b, "[%d] (%d%%) %s\n", i+1, o.Score, o.Text)
		}
		return strings.TrimSpace(b.String())
	}
	compact, _ := json.Marshal(result)
	return string(compact)
}

func writeMessage(w io.Writer, mu *sync.Mutex, framed bool, msg any) error {
	raw, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	mu.Lock()
	defer mu.Unlock()
	if framed {
		_, err = fmt.Fprintf(w, "Content-Length: %d\r\n\r\n%s", len(raw), raw)
		return err
	}
	_, err = w.Write(append(raw, '\n'))
	return err
}

func toolDefinitions() []map[string]any {
	docTypeProp := map[string]any{
		"type":        "string",
		"description": "Document type (optional): all, general, slack, github-issue, proposal, adr, discussion, status-update, technical",
	}
	return []map[string]any{
		{
			"name":        "voice_status",
			"description": "Inspect the running version, whether the binary on disk changed or a newer GitHub Release is available, active voice profile, skill/agent paths, Copilot API & Decisions API availability, and learning convergence stats.",
			"annotations": map[string]any{
				"readOnlyHint":    true,
				"destructiveHint": false,
				"idempotentHint":  true,
				"openWorldHint":   true,
			},
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"check_api":    map[string]any{"type": "boolean", "default": true, "description": "Check live Copilot API auth and models (set false for instant local-only status)"},
					"check_update": map[string]any{"type": "boolean", "description": "Check GitHub Releases for a newer version (defaults to same value as check_api)"},
				},
			},
		},
		{
			"name":        "voice_start_session",
			"description": "Use when the user asks to write, draft, or rewrite multi-paragraph or line-by-line text in their personal voice. Starts a stateful session from rough notes or a draft and returns session_id + scored options for unit 1; follow up every user pick, critique, or edit with voice_feedback so learning persists automatically.",
			"annotations": map[string]any{
				"readOnlyHint":    false,
				"destructiveHint": false,
				"idempotentHint":  false,
				"openWorldHint":   true,
			},
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"text":          map[string]any{"type": "string", "description": "Rough idea, bullet notes, or draft text to write in the user's voice"},
					"unit":          map[string]any{"type": "string", "enum": []string{"paragraph", "line"}, "default": "paragraph"},
					"options_count": map[string]any{"type": "integer", "minimum": 1, "maximum": 5, "default": 3},
					"doc_type":      docTypeProp,
				},
				"required": []string{"text"},
			},
		},
		{
			"name":        "voice_propose",
			"description": "Use when the user asks to write or rewrite a single passage in their personal voice (or regenerate the active unit in a session). Returns 1-5 scored options ranked via Copilot Decisions API + learned rules. Always follow up with voice_feedback when the user picks, critiques, or edits a proposal so voicetune learns at the same time.",
			"annotations": map[string]any{
				"readOnlyHint":    true,
				"destructiveHint": false,
				"idempotentHint":  false,
				"openWorldHint":   true,
			},
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"session_id":       map[string]any{"type": "string", "description": "Active session ID from voice_start_session (omit for standalone)"},
					"idea":             map[string]any{"type": "string", "description": "Idea or rough paragraph/line to write in the user's voice"},
					"unit":             map[string]any{"type": "string", "enum": []string{"paragraph", "line"}, "default": "paragraph"},
					"options_count":    map[string]any{"type": "integer", "minimum": 1, "maximum": 5, "default": 3},
					"doc_type":         docTypeProp,
					"extra_guidance":   map[string]any{"type": "string"},
					"prior_accepted":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"upcoming_context": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional read-only upcoming blocks (such as code blocks or following paragraphs) for grounding"},
				},
			},
		},
		{
			"name":        "voice_rewrite",
			"description": "Rewrite an entire source document or notes in the user's voice in one request, returning a complete document per option. Use when purpose, audience, background, preservation requirements, constraints, or output format need to be supplied. Background context is grounding only and must not be copied into the result; list required content in preserve.",
			"annotations": map[string]any{
				"readOnlyHint":    true,
				"destructiveHint": false,
				"idempotentHint":  false,
				"openWorldHint":   true,
			},
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"source":             map[string]any{"type": "string", "description": "Source text, rough draft, or notes to rewrite in the user's voice"},
					"doc_type":           docTypeProp,
					"purpose":            map[string]any{"type": "string", "description": "What the text should accomplish"},
					"audience":           map[string]any{"type": "string", "description": "Intended reader or audience"},
					"background_context": map[string]any{"type": "string", "description": "Read-only grounding context; do not copy or summarize it into the output"},
					"preserve":           map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Facts, terminology, code, or wording that must remain in the rewrite"},
					"constraints":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Requirements the options must follow"},
					"length":             map[string]any{"type": "string", "description": "Desired length, such as a sentence, short paragraph, or under 200 words"},
					"format":             map[string]any{"type": "string", "description": "Requested output structure, such as bullets, an ADR section, or plain prose"},
					"options_count":      map[string]any{"type": "integer", "minimum": 1, "maximum": 5, "default": 3},
				},
				"required": []string{"source"},
			},
		},
		{
			"name":        "voice_feedback",
			"description": "ALWAYS call when the user picks an option, critiques tone/wording, asks for a revision, or supplies their own phrasing because none of the options fit (action=custom or edit with edited_text, optionally with feedback explaining why or learn_mode=skip for content-only changes). If the response returns needs_clarification=true with pending_edit_id, ask the user why they changed it (content-only vs style reason) and follow up with action=clarify + pending_edit_id. Works in a session or standalone, persists learned style rules, avoided phrases, and golden edit pairs, and reports what was learned. Also supports session back/status.",
			"annotations": map[string]any{
				"readOnlyHint":    false,
				"destructiveHint": false,
				"idempotentHint":  false,
				"openWorldHint":   true,
			},
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"session_id":      map[string]any{"type": "string", "description": "Session ID from voice_start_session (omit for standalone feedback/edits/choices)"},
					"action":          map[string]any{"type": "string", "enum": []string{"accept", "edit", "custom", "clarify", "revise", "more", "keep", "skip", "back", "status"}},
					"selected_option": map[string]any{"type": "integer", "minimum": 1, "description": "1-based option index when action=accept or edit"},
					"feedback":        map[string]any{"type": "string", "description": "Natural-language critique, style preference, or reason for an edit/custom phrasing (can be supplied in 1 step alongside edited_text/custom_text, or with action=clarify)"},
					"edited_text":     map[string]any{"type": "string", "description": "User's edited version or own phrasing when action=edit or custom"},
					"custom_text":     map[string]any{"type": "string", "description": "Alias for edited_text when the user supplies their own phrasing"},
					"proposed_text":   map[string]any{"type": "string", "description": "Original or chosen AI proposal when sending standalone edit, custom phrasing, choice, or feedback"},
					"rejected_texts":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Unchosen option texts when recording a standalone choice from voice_propose"},
					"learn_mode":      map[string]any{"type": "string", "enum": []string{"auto", "skip", "force"}, "description": "Controls learning on edits/custom phrasing: auto (default; asks clarification on large unexplained divergences), skip (content/scope change only — do not learn), force (learn from diff even without a reason)"},
					"pending_edit_id": map[string]any{"type": "string", "description": "Pending edit ID returned when needs_clarification=true; pass with action=clarify plus learn_mode=skip or feedback=<reason>"},
					"doc_type":        docTypeProp,
					"unit":            map[string]any{"type": "string", "enum": []string{"paragraph", "line"}, "description": "Switch remaining session units to paragraph or line mode"},
					"options_count":   map[string]any{"type": "integer", "minimum": 1, "maximum": 5, "description": "Update options_count for subsequent proposals in this session"},
				},
			},
		},
		{
			"name":        "voice_score",
			"description": "Score text against the user's voice profile and learned rules using Copilot Decisions API and deterministic style checks.",
			"annotations": map[string]any{
				"readOnlyHint":    true,
				"destructiveHint": false,
				"idempotentHint":  true,
				"openWorldHint":   true,
			},
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"text":     map[string]any{"type": "string"},
					"doc_type": docTypeProp,
				},
				"required": []string{"text"},
			},
		},
		{
			"name":        "voice_rules",
			"description": "List, add, remove, remove_phrase, or clear persistent learned style rules.",
			"annotations": map[string]any{
				"readOnlyHint":    false,
				"destructiveHint": true,
				"idempotentHint":  false,
				"openWorldHint":   true,
			},
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":   map[string]any{"type": "string", "enum": []string{"list", "add", "remove", "remove_phrase", "clear"}, "default": "list"},
					"text":     map[string]any{"type": "string", "description": "Rule/feedback text when action=add"},
					"doc_type": docTypeProp,
					"raw":      map[string]any{"type": "boolean", "default": false, "description": "When action=add, store text verbatim without LLM extraction"},
					"rule_id":  map[string]any{"type": "string", "description": "Rule ID when action=remove"},
					"phrase":   map[string]any{"type": "string", "description": "Avoided phrase to remove when action=remove_phrase"},
				},
			},
		},
		{
			"name":        "voice_sync_profile",
			"description": "Preview (apply=false, returns plan_id and diffs) or write (apply=true, pass plan_id to apply the previewed plan instantly without re-running the LLM) learned updates to voice-profile.md and an optional writing sample. Does not write skill or agent instructions.",
			"annotations": map[string]any{
				"readOnlyHint":    false,
				"destructiveHint": true,
				"idempotentHint":  false,
				"openWorldHint":   true,
			},
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"apply":          map[string]any{"type": "boolean", "default": false, "description": "Preview diffs and return plan_id when false; write files when true"},
					"plan_id":        map[string]any{"type": "string", "description": "Plan ID from a prior apply=false preview; skips re-running the LLM when applying"},
					"sample_name":    map[string]any{"type": "string", "description": "Optional filename slug for saving a new writing sample"},
					"sample_content": map[string]any{"type": "string", "description": "Optional accepted text to save under writing-samples/"},
				},
			},
		},
		{
			"name":        "voice_reload",
			"description": "Hot-swap the running voicetune MCP server process in-place (via execve) to pick up a newly installed binary on disk while keeping active drafting sessions alive. Set upgrade=true to download and verify the latest GitHub Release first.",
			"annotations": map[string]any{
				"readOnlyHint":    false,
				"destructiveHint": false,
				"idempotentHint":  false,
				"openWorldHint":   true,
			},
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"upgrade": map[string]any{"type": "boolean", "default": false, "description": "Download and install the latest GitHub Release binary before reloading"},
					"force":   map[string]any{"type": "boolean", "default": false, "description": "Reload in-place even if the binary on disk matches the running process"},
				},
			},
		},
	}
}
