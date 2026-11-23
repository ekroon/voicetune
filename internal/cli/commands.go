package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/ekroon/voicetune/internal/engine"
	"github.com/ekroon/voicetune/internal/selfupdate"
	"github.com/ekroon/voicetune/internal/voice"
)

func runFeedback(args []string, stdout, stderr io.Writer) error {
	var docType, voiceDir, model string
	var rawOnly bool
	fs := flag.NewFlagSet("feedback", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: voicetune feedback [flags] <preference note>")
		fmt.Fprintln(stderr, "\nDistill and save a reusable writing-style preference.")
		fs.PrintDefaults()
	}
	fs.StringVar(&docType, "type", "all", "document type scope (all, slack, github-issue, proposal, discussion, status-update, technical)")
	fs.StringVar(&docType, "t", "all", "shorthand for --type")
	fs.StringVar(&voiceDir, "voice", "", "path to voice directory")
	fs.StringVar(&model, "model", "", "Copilot model ID override")
	fs.BoolVar(&rawOnly, "raw", false, "store the note verbatim without LLM distillation")
	if err := parseInterleaved(fs, args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	note := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if note == "" {
		return errors.New("usage: voicetune feedback [--type <doc-type>] <preference note>")
	}

	eng, err := buildEngine(voiceDir, model)
	if err != nil {
		return err
	}

	if rawOnly {
		r, added, err := eng.Store.AddRule(note, docType, "manual")
		if err != nil {
			return err
		}
		if added {
			_, _ = fmt.Fprintf(stdout, "Added rule [%s] (%s): %s\n", r.ID, r.DocType, r.Text)
		} else {
			_, _ = fmt.Fprintf(stdout, "Reinforced rule [%s] (x%d): %s\n", r.ID, r.Reinforcements, r.Text)
		}
		return nil
	}

	lr, err := eng.LearnFromFeedback(context.Background(), note, docType, "")
	if err != nil {
		return err
	}
	for _, r := range lr.AddedRules {
		_, _ = fmt.Fprintf(stdout, "Added rule [%s] (%s): %s\n", r.ID, r.DocType, r.Text)
	}
	for _, r := range lr.ReinforcedRules {
		_, _ = fmt.Fprintf(stdout, "Reinforced rule [%s] (x%d): %s\n", r.ID, r.Reinforcements, r.Text)
	}
	if len(lr.AvoidedPhrases) > 0 {
		_, _ = fmt.Fprintf(stdout, "Added avoided phrases: %s\n", strings.Join(lr.AvoidedPhrases, ", "))
	}
	return nil
}

func runRules(args []string, stdout, stderr io.Writer) error {
	var voiceDir, docType string
	var asJSON, resetAll bool
	fs := flag.NewFlagSet("rules", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: voicetune rules [list | add <text> | rm <id> | rm-phrase <phrase> | clear] [flags]")
		fmt.Fprintln(stderr, "\nInspect or manage learned writing-style rules and avoided phrases.")
		fs.PrintDefaults()
	}
	fs.StringVar(&voiceDir, "voice", "", "path to voice directory")
	fs.StringVar(&docType, "type", "all", "with add: document type scope")
	fs.StringVar(&docType, "t", "all", "shorthand for --type")
	fs.BoolVar(&asJSON, "json", false, "output JSON")
	fs.BoolVar(&resetAll, "all", false, "with clear: also clear golden pairs and stats")
	if err := parseInterleaved(fs, args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	eng, err := buildEngine(voiceDir, "")
	if err != nil {
		return err
	}

	sub := "list"
	rest := fs.Args()
	if len(rest) > 0 {
		sub = strings.ToLower(rest[0])
		rest = rest[1:]
	}

	switch sub {
	case "list", "ls":
		if len(rest) > 0 {
			return fmt.Errorf("unexpected argument %q for `rules list`", rest[0])
		}
		snap := eng.Store.Snapshot()
		if asJSON {
			enc := json.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(map[string]any{
				"voice":            eng.Profile.Name,
				"rules":            snap.Rules,
				"rejected_phrases": snap.RejectedPhrases,
				"golden_pairs":     len(snap.GoldenPairs),
			})
		}
		if len(snap.Rules) == 0 && len(snap.RejectedPhrases) == 0 {
			fmt.Fprintf(stdout, "No learned rules yet for %s.\n", eng.Profile.Name)
			return nil
		}
		fmt.Fprintf(stdout, "Learned rules for %s (%d rules, %d golden pairs):\n", eng.Profile.Name, len(snap.Rules), len(snap.GoldenPairs))
		for _, r := range snap.Rules {
			fmt.Fprintf(stdout, "  [%s] (%s, x%d, %s) %s\n", r.ID, r.DocType, r.Reinforcements, r.Source, r.Text)
		}
		if len(snap.RejectedPhrases) > 0 {
			fmt.Fprintf(stdout, "Avoided phrases: %s\n", strings.Join(snap.RejectedPhrases, ", "))
		}
		return nil

	case "add":
		text := strings.TrimSpace(strings.Join(rest, " "))
		if text == "" {
			return errors.New("usage: voicetune rules add [--type <doc-type>] <rule text>")
		}
		r, added, err := eng.Store.AddRule(text, docType, "manual")
		if err != nil {
			return err
		}
		if added {
			fmt.Fprintf(stdout, "Added [%s] (%s): %s\n", r.ID, r.DocType, r.Text)
		} else {
			fmt.Fprintf(stdout, "Reinforced [%s] (x%d): %s\n", r.ID, r.Reinforcements, r.Text)
		}
		return nil

	case "rm", "remove", "delete":
		if len(rest) == 0 {
			return errors.New("usage: voicetune rules rm <rule-id>")
		}
		removed, err := eng.Store.RemoveRule(rest[0])
		if err != nil {
			return err
		}
		if !removed {
			return fmt.Errorf("rule %q not found", rest[0])
		}
		fmt.Fprintf(stdout, "Removed rule %s\n", rest[0])
		return nil

	case "rm-phrase", "remove-phrase":
		phrase := strings.TrimSpace(strings.Join(rest, " "))
		if phrase == "" {
			return errors.New("usage: voicetune rules rm-phrase <phrase>")
		}
		removed, err := eng.Store.RemoveRejectedPhrase(phrase)
		if err != nil {
			return err
		}
		if !removed {
			return fmt.Errorf("avoided phrase %q not found", phrase)
		}
		fmt.Fprintf(stdout, "Removed avoided phrase %q\n", phrase)
		return nil

	case "clear":
		if err := eng.Store.ClearRules(resetAll); err != nil {
			return err
		}
		if resetAll {
			_, _ = fmt.Fprintln(stdout, "Cleared all learned rules, golden pairs, and stats.")
		} else {
			_, _ = fmt.Fprintln(stdout, "Cleared learned rules.")
		}
		return nil

	default:
		return fmt.Errorf("unknown rules subcommand %q (use list, add, rm, rm-phrase, clear)", sub)
	}
}

func runScore(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	var docType, voiceDir, model, filePath string
	var asJSON, plain bool
	fs := flag.NewFlagSet("score", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: voicetune score [flags] [text...]")
		fmt.Fprintln(stderr, "\nScore text against your voice profile and learned rules via Copilot Decisions API.")
		fs.PrintDefaults()
	}
	fs.StringVar(&docType, "type", "", "document type")
	fs.StringVar(&docType, "t", "", "shorthand for --type")
	fs.StringVar(&voiceDir, "voice", "", "path to voice directory")
	fs.StringVar(&model, "model", "", "Copilot model ID override")
	fs.StringVar(&filePath, "file", "", "read text from file")
	fs.StringVar(&filePath, "f", "", "shorthand for --file")
	fs.BoolVar(&asJSON, "json", false, "output JSON")
	fs.BoolVar(&plain, "plain", false, "disable ANSI colors")
	if err := parseInterleaved(fs, args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	var text string
	switch {
	case filePath != "":
		b, err := os.ReadFile(filePath)
		if err != nil {
			return err
		}
		text = string(b)
	case fs.NArg() > 0:
		text = strings.Join(fs.Args(), " ")
	case !isTTYReader(stdin):
		b, err := io.ReadAll(stdin)
		if err != nil {
			return err
		}
		text = string(b)
	default:
		return errors.New("usage: voicetune score [--type <doc-type>] <text> or -f <file>")
	}

	eng, err := buildEngine(voiceDir, model)
	if err != nil {
		return err
	}
	cand, err := eng.ScoreText(context.Background(), text, docType, nil)
	if err != nil {
		return err
	}
	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(cand)
	}

	st := newStyler(stdout, plain)
	fmt.Fprintf(stdout, "Voice match: %s  (scorer: %s)\n", st.scoreBadge(cand.Score, cand.Tags), cand.Scorer)
	for k, v := range cand.Breakdown {
		fmt.Fprintf(stdout, "  %-22s %.0f%%\n", k, v*100)
	}
	if len(cand.Heuristics.Issues) > 0 {
		fmt.Fprintf(stdout, "Heuristic flags: %s\n", strings.Join(cand.Heuristics.Issues, "; "))
	}
	return nil
}

func runSync(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	var voiceDir, model, sampleFile, sampleName string
	var apply, dryRun, includeSkill, includeAgent, asJSON, plain bool
	fs := flag.NewFlagSet("sync", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: voicetune sync [flags]")
		fmt.Fprintln(stderr, "\nPreview or apply learned style rules back into voice-profile.md, SKILL.md, and *.agent.md.")
		fs.PrintDefaults()
	}
	fs.StringVar(&voiceDir, "voice", "", "path to voice directory")
	fs.StringVar(&model, "model", "", "Copilot model ID override")
	fs.BoolVar(&apply, "apply", false, "write proposed updates to disk without prompting")
	fs.BoolVar(&dryRun, "dry-run", false, "preview diffs only without prompting or writing files")
	fs.BoolVar(&includeSkill, "skill", true, "include SKILL.md if present")
	fs.BoolVar(&includeAgent, "agent", true, "include *.agent.md if present")
	fs.StringVar(&sampleFile, "sample", "", "also save a text/markdown file as a new writing sample")
	fs.StringVar(&sampleName, "sample-name", "", "filename slug for --sample")
	fs.BoolVar(&asJSON, "json", false, "output sync plan as JSON")
	fs.BoolVar(&plain, "plain", false, "disable ANSI colors")
	if err := parseInterleaved(fs, args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if dryRun {
		apply = false
	}

	eng, err := buildEngine(voiceDir, model)
	if err != nil {
		return err
	}

	var sampleContent string
	if sampleFile != "" {
		b, err := os.ReadFile(sampleFile)
		if err != nil {
			return err
		}
		sampleContent = string(b)
	}

	st := newStyler(stdout, plain)
	if !asJSON {
		var targetNames []string
		if eng.Profile.ProfilePath != "" {
			targetNames = append(targetNames, "voice-profile.md")
		}
		if includeSkill && eng.Profile.SkillPath != "" {
			targetNames = append(targetNames, "SKILL.md")
		}
		if includeAgent && eng.Profile.AgentPath != "" {
			targetNames = append(targetNames, "agent")
		}
		if len(targetNames) > 0 {
			fmt.Fprintf(stderr, "%s\n", st.dim("Planning sync across "+strings.Join(targetNames, ", ")+"..."))
		}
	}

	plan, err := eng.PlanSync(context.Background(), engine.SyncOptions{
		IncludeSkill:  includeSkill,
		IncludeAgent:  includeAgent,
		IncludeSample: sampleContent != "",
		SampleName:    sampleName,
		SampleContent: sampleContent,
	})
	if err != nil {
		return err
	}

	if asJSON {
		if apply && len(plan.Changes) > 0 {
			if _, err := engine.ApplySync(plan); err != nil {
				return err
			}
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(plan)
	}

	fmt.Fprintf(stdout, "%s · voice: %s (%s)\n", st.bold("voicetune sync"), st.cyan(plan.VoiceName), plan.VoiceRoot)
	fmt.Fprintf(stdout, "Considered %d learned rules and %d golden edits.\n", plan.RulesConsidered, plan.PairsConsidered)

	if len(plan.Changes) == 0 {
		_, _ = fmt.Fprintln(stdout, plan.Summary)
		return nil
	}

	for _, ch := range plan.Changes {
		_, _ = fmt.Fprintf(stdout, "\n%s %s\n", st.bold("["+ch.Target+"]"), ch.Path)
		if ch.Reason != "" {
			_, _ = fmt.Fprintf(stdout, "Reason: %s\n", ch.Reason)
		}
		_, _ = fmt.Fprintln(stdout, st.renderDiff(ch.Diff))
	}

	shouldApply := apply
	prompted := false
	if !shouldApply && !dryRun && isTTYReader(stdin) {
		prompted = true
		_, _ = fmt.Fprint(stderr, st.cyan("\nApply these updates? [y/N]: "))
		line, _ := bufio.NewReader(stdin).ReadString('\n')
		ans := strings.ToLower(strings.TrimSpace(line))
		shouldApply = ans == "y" || ans == "yes"
	}

	if !shouldApply {
		if prompted {
			_, _ = fmt.Fprintln(stdout, st.dim("\nCancelled; no files written."))
		} else {
			_, _ = fmt.Fprintf(stdout, "%s\n", st.dim("\nDry run only. Re-run with `voicetune sync"+voiceFlagHint(voiceDir)+" --apply` to write these files."))
		}
		return nil
	}

	written, err := engine.ApplySync(plan)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "\n%s %d file(s):\n", st.green("Updated"), len(written))
	for _, p := range written {
		fmt.Fprintf(stdout, "  - %s\n", p)
	}
	if plan.ReinstallHint != "" {
		fmt.Fprintf(stdout, "%s %s\n", st.dim("Refresh installed Copilot plugin with:"), plan.ReinstallHint)
	}
	return nil
}

func runStats(args []string, stdout, stderr io.Writer) error {
	var voiceDir string
	var asJSON bool
	fs := flag.NewFlagSet("stats", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: voicetune stats [flags]")
		fmt.Fprintln(stderr, "\nShow learning and convergence metrics (first-try accept rate, avg rounds/unit).")
		fs.PrintDefaults()
	}
	fs.StringVar(&voiceDir, "voice", "", "path to voice directory")
	fs.BoolVar(&asJSON, "json", false, "output JSON")
	if err := parseInterleaved(fs, args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	eng, err := buildEngine(voiceDir, "")
	if err != nil {
		return err
	}
	st := eng.Store.Stats()
	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]any{
			"voice": eng.Profile.Name,
			"store": eng.Store.Path(),
			"stats": st,
		})
	}

	fmt.Fprintf(stdout, "Voice: %s\n", eng.Profile.Name)
	fmt.Fprintf(stdout, "Units drafted:      %d\n", st.TotalUnits)
	fmt.Fprintf(stdout, "Learned rules:      %d\n", st.RulesCount)
	fmt.Fprintf(stdout, "Golden edit pairs:  %d\n", st.GoldenPairsCount)
	if st.TotalUnits > 0 {
		fmt.Fprintf(stdout, "First-try accept:   %.0f%%\n", st.FirstTryAcceptRate*100)
		fmt.Fprintf(stdout, "Avg rounds / unit:  %.2f\n", st.AvgRoundsPerUnit)
		fmt.Fprintf(stdout, "Avg edit distance:  %.0f%%\n", st.AvgEditRatio*100)
	}
	if st.HasTrendComparison {
		fmt.Fprintf(stdout, "Convergence trend:  first-try %.0f%% -> %.0f%% · rounds %.2f -> %.2f\n",
			st.EarlyFirstTryRate*100, st.RecentFirstTryRate*100,
			st.EarlyAvgRounds, st.RecentAvgRounds,
		)
	}
	return nil
}

func runDoctor(args []string, version string, stdout, stderr io.Writer) error {
	var voiceDir, model string
	var asJSON bool
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: voicetune doctor [flags]")
		fmt.Fprintln(stderr, "\nCheck Copilot API authentication, available models, Decisions API, version, and detected voice profile.")
		fs.PrintDefaults()
	}
	fs.StringVar(&voiceDir, "voice", "", "path to voice directory")
	fs.StringVar(&model, "model", "", "Copilot model ID override")
	fs.BoolVar(&asJSON, "json", false, "output JSON")
	if err := parseInterleaved(fs, args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	eng, err := buildEngine(voiceDir, model)
	if err != nil {
		return err
	}
	ctx := context.Background()

	report := map[string]any{
		"version":       version,
		"voice_name":    eng.Profile.Name,
		"voice_root":    eng.Profile.RootDir,
		"profile_path":  eng.Profile.ProfilePath,
		"skill_path":    eng.Profile.SkillPath,
		"agent_path":    eng.Profile.AgentPath,
		"samples_count": len(eng.Profile.Samples),
		"store_path":    eng.Store.Path(),
		"learned_rules": len(eng.Store.Snapshot().Rules),
	}

	relCtx, cancelRel := context.WithTimeout(ctx, 4*time.Second)
	rel, relErr := selfupdate.LatestRelease(relCtx, selfupdate.RepoName())
	cancelRel()
	if relErr == nil {
		report["latest_release"] = rel.TagName
		report["update_available"] = selfupdate.CompareVersions(version, rel.TagName) < 0
	}

	creds, authErr := eng.Client.Credentials(ctx)
	if authErr != nil {
		report["auth_ok"] = false
		report["auth_error"] = authErr.Error()
	} else {
		report["auth_ok"] = true
		report["auth_source"] = creds.Source
		report["auth_mode"] = creds.Mode
		report["api_base"] = creds.BaseURL
		if models, err := eng.Client.ListModels(ctx); err == nil {
			report["models_count"] = len(models)
			if w, err := eng.Client.PickWriterModel(ctx, model); err == nil {
				report["writer_model"] = w
				report["fast_model"] = eng.Client.PickFastModel(ctx, w)
			}
			report["decisions_model"] = eng.Client.DecisionModel(ctx)
			report["embedding_model"] = eng.Client.EmbeddingModel(ctx)
		} else {
			report["models_error"] = err.Error()
		}
	}

	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(report)
	}

	versionLine := version
	if relErr == nil {
		if selfupdate.CompareVersions(version, rel.TagName) < 0 {
			versionLine = fmt.Sprintf("%s (update available: %s — run `voicetune upgrade`)", version, rel.TagName)
		} else {
			versionLine = fmt.Sprintf("%s (latest)", version)
		}
	}
	fmt.Fprintf(stdout, "Version:        %s\n", versionLine)
	fmt.Fprintf(stdout, "Voice:          %s (%s)\n", eng.Profile.Name, eng.Profile.RootDir)
	fmt.Fprintf(stdout, "Profile file:   %s\n", emptyDash(eng.Profile.ProfilePath))
	fmt.Fprintf(stdout, "Skill file:     %s\n", emptyDash(eng.Profile.SkillPath))
	fmt.Fprintf(stdout, "Agent file:     %s\n", emptyDash(eng.Profile.AgentPath))
	fmt.Fprintf(stdout, "Samples:        %d\n", len(eng.Profile.Samples))
	fmt.Fprintf(stdout, "Learning store: %s (%d rules)\n", eng.Store.Path(), len(eng.Store.Snapshot().Rules))
	if authErr != nil {
		fmt.Fprintf(stdout, "Copilot API:    ERROR (%v)\n", authErr)
		return authErr
	}
	fmt.Fprintf(stdout, "Copilot API:    OK (%s via %s -> %s)\n", creds.Mode, creds.Source, creds.BaseURL)
	fmt.Fprintf(stdout, "Writer model:   %v\n", report["writer_model"])
	fmt.Fprintf(stdout, "Fast model:     %v\n", report["fast_model"])
	fmt.Fprintf(stdout, "Decisions API:  %s\n", emptyNone(fmt.Sprintf("%v", report["decisions_model"])))
	fmt.Fprintf(stdout, "Embeddings API: %s\n", emptyNone(fmt.Sprintf("%v", report["embedding_model"])))
	return nil
}

func runUpgrade(args []string, version string, stdout, stderr io.Writer) error {
	var checkOnly, force, asJSON bool
	var targetVersion string
	fs := flag.NewFlagSet("upgrade", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: voicetune upgrade [--check] [--force] [--version vX.Y.Z] [--json]")
		fmt.Fprintln(stderr, "\nCheck for or install the latest verified GitHub Release binary.")
		fs.PrintDefaults()
	}
	fs.BoolVar(&checkOnly, "check", false, "only check if a newer release is available without installing")
	fs.BoolVar(&force, "force", false, "reinstall even if already on the latest version")
	fs.StringVar(&targetVersion, "version", "", "install a specific release tag (default: latest)")
	fs.BoolVar(&asJSON, "json", false, "output JSON")
	if err := parseInterleaved(fs, args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	ctx := context.Background()
	repo := selfupdate.RepoName()
	if checkOnly {
		rel, err := selfupdate.LatestRelease(ctx, repo)
		if err != nil {
			return err
		}
		updateAvail := selfupdate.CompareVersions(version, rel.TagName) < 0
		if asJSON {
			enc := json.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(map[string]any{
				"repo":             repo,
				"current_version":  version,
				"latest_version":   rel.TagName,
				"update_available": updateAvail,
				"release_url":      rel.HTMLURL,
			})
		}
		if updateAvail {
			fmt.Fprintf(stdout, "Update available: %s -> %s (%s)\n", version, rel.TagName, rel.HTMLURL)
		} else {
			fmt.Fprintf(stdout, "Already on latest version (%s).\n", version)
		}
		return nil
	}

	res, err := selfupdate.Upgrade(ctx, selfupdate.UpgradeOptions{
		Repo:           repo,
		CurrentVersion: version,
		TargetVersion:  targetVersion,
		Force:          force,
	})
	if err != nil {
		return err
	}
	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(res)
	}
	if res.AlreadyUpToDate {
		fmt.Fprintf(stdout, "Already up to date (%s).\n", res.LatestVersion)
		return nil
	}
	fmt.Fprintf(stdout, "Upgraded voicetune: %s -> %s (%s)\n", res.PreviousVersion, res.LatestVersion, res.TargetPath)
	return nil
}

func runInit(args []string, stdout, stderr io.Writer) error {
	var name string
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: voicetune init [--name <name>] [dir]")
		fmt.Fprintln(stderr, "\nCreate a starter generic voice profile directory (defaults to ~/.config/voicetune/voices/default).")
		fs.PrintDefaults()
	}
	fs.StringVar(&name, "name", "", "voice profile display name")
	if err := parseInterleaved(fs, args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	dir := ""
	explicitDir := false
	if fs.NArg() > 0 {
		dir = fs.Arg(0)
		explicitDir = true
	}
	checkDir := dir
	if checkDir == "" {
		checkDir = voice.ConfigDir() + "/voices/default"
	}
	_, existedErr := os.Stat(checkDir + "/voice-profile.md")
	alreadyExisted := existedErr == nil

	prof, err := voice.InitVoiceDir(dir, name)
	if err != nil {
		return err
	}
	displayName := prof.Name
	if strings.TrimSpace(name) != "" {
		displayName = strings.TrimSpace(name)
	}
	if alreadyExisted {
		fmt.Fprintf(stdout, "Voice profile %q already initialized at %s (kept existing voice-profile.md)\n", displayName, prof.RootDir)
	} else {
		fmt.Fprintf(stdout, "Initialized voice profile %q at %s\n", displayName, prof.RootDir)
	}
	fmt.Fprintf(stdout, "Profile: %s\n", prof.ProfilePath)
	fmt.Fprintf(stdout, "Samples: drop .md/.txt examples into %s\n", prof.SamplesDir)
	if explicitDir {
		fmt.Fprintf(stdout, "Start drafting:\n  voicetune draft --voice %s \"Your rough idea here\"\n", prof.RootDir)
		fmt.Fprintf(stdout, "Or set as default:\n  export VOICETUNE_VOICE_DIR=%s\n", prof.RootDir)
	} else {
		fmt.Fprintf(stdout, "Start drafting:\n  voicetune draft \"Your rough idea here\"\n")
	}
	return nil
}

func emptyDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

func emptyNone(s string) string {
	if strings.TrimSpace(s) == "" || s == "<nil>" {
		return "unavailable (using LLM fallback)"
	}
	return s
}
