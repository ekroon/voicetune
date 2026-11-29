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
	"os/exec"
	"strconv"
	"strings"

	"github.com/ekroon/voicetune/internal/engine"
	"github.com/ekroon/voicetune/internal/voice"
)

type draftFlags struct {
	unit     string
	options  int
	docType  string
	model    string
	voiceDir string
	filePath string
	outPath  string
	auto     bool
	asJSON   bool
	plain    bool
}

func runDraft(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	var cfg draftFlags
	fs := flag.NewFlagSet("draft", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: voicetune draft [flags] [text...]")
		fmt.Fprintln(stderr, "\nStep through rough ideas or a draft paragraph-by-paragraph or line-by-line.")
		fmt.Fprintln(stderr, "Press Enter to accept [1], pick a number, or type feedback directly to improve suggestions.")
		fs.PrintDefaults()
	}
	fs.StringVar(&cfg.unit, "unit", "paragraph", "granularity: paragraph or line")
	fs.StringVar(&cfg.unit, "u", "paragraph", "shorthand for --unit")
	fs.IntVar(&cfg.options, "options", 3, "number of options to show (1-5)")
	fs.IntVar(&cfg.options, "n", 3, "shorthand for --options")
	fs.StringVar(&cfg.docType, "type", "", "document type: general, slack, github-issue, proposal, adr, discussion, status-update, technical")
	fs.StringVar(&cfg.docType, "t", "", "shorthand for --type")
	fs.StringVar(&cfg.model, "model", "", "Copilot model ID override")
	fs.StringVar(&cfg.model, "m", "", "shorthand for --model")
	fs.StringVar(&cfg.voiceDir, "voice", "", "path to voice plugin, skill, or profile directory")
	fs.StringVar(&cfg.filePath, "file", "", "read rough notes or draft from a file")
	fs.StringVar(&cfg.filePath, "f", "", "shorthand for --file")
	fs.StringVar(&cfg.outPath, "out", "", "write final accepted text to a file")
	fs.StringVar(&cfg.outPath, "o", "", "shorthand for --out")
	fs.BoolVar(&cfg.auto, "auto", false, "non-interactive: accept top Decisions-API-ranked option per unit")
	fs.BoolVar(&cfg.asJSON, "json", false, "print machine-readable JSON (implies --auto)")
	fs.BoolVar(&cfg.plain, "plain", false, "disable ANSI colors")

	if err := parseInterleaved(fs, args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if cfg.asJSON {
		cfg.auto = true
	}

	unitMode, err := parseUnitMode(cfg.unit)
	if err != nil {
		return err
	}
	if cfg.options < 1 || cfg.options > 5 {
		return errors.New("--options must be between 1 and 5")
	}

	eng, err := buildEngine(cfg.voiceDir, cfg.model)
	if err != nil {
		return err
	}

	st := newStyler(stderr, cfg.plain)
	promptReader := stdin
	var ttyFile *os.File
	defer func() {
		if ttyFile != nil {
			_ = ttyFile.Close()
		}
	}()

	// Resolve source text: -f file, positional args, piped stdin, or interactive prompt.
	var rawInput string
	switch {
	case cfg.filePath != "":
		b, err := os.ReadFile(cfg.filePath)
		if err != nil {
			return fmt.Errorf("read %s: %w", cfg.filePath, err)
		}
		rawInput = string(b)
	case fs.NArg() > 0:
		rawInput = strings.Join(fs.Args(), " ")
	case !isTTYReader(stdin):
		b, err := io.ReadAll(stdin)
		if err != nil {
			return err
		}
		rawInput = string(b)
		if !cfg.auto {
			// If draft came via pipe, try /dev/tty for interactive choices; fall back to --auto if none.
			if f, err := os.Open("/dev/tty"); err == nil {
				ttyFile = f
				promptReader = f
			} else {
				cfg.auto = true
			}
		}
	default:
		fmt.Fprintln(stderr, st.bold("voicetune")+" "+st.dim("— paste or type your rough idea/draft (blank line twice or Ctrl-D to start):"))
		rawInput, err = readMultilineIdea(bufio.NewReader(stdin))
		if err != nil {
			return err
		}
	}

	rawInput = strings.TrimSpace(rawInput)
	if rawInput == "" {
		return errors.New("no input text provided; pass text as an argument, use -f <file>, or pipe via stdin")
	}

	docType := strings.TrimSpace(cfg.docType)
	if docType == "" {
		docType = voice.DetectDocType(rawInput)
	}

	units := voice.SplitUnits(rawInput, unitMode)
	if len(units) == 0 {
		return errors.New("input contained no draftable units")
	}

	ctx := context.Background()
	if cfg.auto {
		return runAutoDraft(ctx, eng, units, unitMode, docType, cfg, stdout, stderr)
	}
	return runInteractiveDraft(ctx, eng, units, unitMode, docType, cfg, promptReader, stdout, stderr, st)
}

func runAutoDraft(
	ctx context.Context,
	eng *engine.Engine,
	units []voice.Unit,
	unitMode voice.UnitMode,
	docType string,
	cfg draftFlags,
	stdout, stderr io.Writer,
) error {
	type autoUnitResult struct {
		Index    int                `json:"index"`
		Original string             `json:"original"`
		Chosen   string             `json:"chosen"`
		Score    int                `json:"score"`
		Scorer   string             `json:"scorer,omitempty"`
		Options  []engine.Candidate `json:"options,omitempty"`
	}

	var accepted []string
	var details []autoUnitResult

	for i, u := range units {
		if u.IsFixed {
			accepted = append(accepted, u.Original)
			details = append(details, autoUnitResult{Index: u.Index, Original: u.Original, Chosen: u.Original, Score: 100})
			continue
		}
		res, err := eng.Propose(ctx, engine.ProposeRequest{
			Idea:            u.Original,
			DocType:         docType,
			UnitMode:        unitMode,
			OptionsCount:    cfg.options,
			PriorAccepted:   accepted,
			UpcomingContext: collectUpcomingAfter(units, i, 3),
		})
		if err != nil {
			return fmt.Errorf("unit %d: %w", u.Index+1, err)
		}
		best := res.Options[0]
		accepted = append(accepted, best.Text)
		details = append(details, autoUnitResult{
			Index:    u.Index,
			Original: u.Original,
			Chosen:   best.Text,
			Score:    best.Score,
			Scorer:   res.ScorerModel,
			Options:  res.Options,
		})
	}

	hasAccepted := make([]bool, len(units))
	for i := range units {
		hasAccepted[i] = true
	}
	finalText := voice.JoinByParagraph(units, accepted, hasAccepted, unitMode)
	if cfg.outPath != "" {
		if err := os.WriteFile(cfg.outPath, []byte(finalText+"\n"), 0o644); err != nil {
			return fmt.Errorf("write %s: %w", cfg.outPath, err)
		}
	}

	if cfg.asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]any{
			"voice":    eng.Profile.Name,
			"doc_type": docType,
			"unit":     unitMode,
			"text":     finalText,
			"units":    details,
		})
	}

	fmt.Fprintln(stdout, finalText)
	_ = stderr
	return nil
}

func runInteractiveDraft(
	ctx context.Context,
	eng *engine.Engine,
	units []voice.Unit,
	unitMode voice.UnitMode,
	docType string,
	cfg draftFlags,
	stdin io.Reader,
	stdout, stderr io.Writer,
	st styler,
) error {
	reader := bufio.NewReader(stdin)
	accepted := make([]string, len(units))
	hasAccepted := make([]bool, len(units))
	learnedRulesSession := 0
	goldenEditsSession := 0
	choicePairsSession := 0

	activeRules := eng.Store.ActiveRules(docType, 50)
	totalRules := len(eng.Store.Snapshot().Rules)
	rulesSummary := fmt.Sprintf("%d", len(activeRules))
	if totalRules != len(activeRules) {
		rulesSummary = fmt.Sprintf("%d/%d", len(activeRules), totalRules)
	}
	fmt.Fprintf(stderr, "%s · voice: %s · type: %s · unit: %s · options: %d · learned rules: %s\n",
		st.bold("voicetune"),
		st.cyan(eng.Profile.Name),
		docType,
		unitMode,
		cfg.options,
		rulesSummary,
	)

	i := 0
	for i < len(units) {
		u := units[i]
		if u.IsFixed {
			accepted[i] = u.Original
			hasAccepted[i] = true
			label := "code block"
			if u.FixedKind == "heading" {
				label = "heading"
			}
			fmt.Fprintf(stderr, "\n%s\n%s\n", st.dim(fmt.Sprintf("Unit %d/%d — %s kept verbatim", i+1, len(units), label)), u.Original)
			i++
			continue
		}

		var feedbackNotes []string
		var rejectedDrafts []string
		rounds := 0
		needsGenerate := true
		var res engine.ProposeResult

		for {
			if needsGenerate {
				rounds++
				prior := collectAcceptedBefore(accepted, hasAccepted, i)

				fmt.Fprintf(stderr, "\n%s\n%s\n",
					st.bold(fmt.Sprintf("Unit %d/%d", i+1, len(units)))+" "+st.dim("— source:"),
					st.dim(indentLines(u.Original, "  ")),
				)
				fmt.Fprintf(stderr, "%s", st.dim("  Drafting & scoring..."))

				var err error
				res, err = eng.Propose(ctx, engine.ProposeRequest{
					Idea:            u.Original,
					DocType:         docType,
					UnitMode:        unitMode,
					OptionsCount:    cfg.options,
					PriorAccepted:   prior,
					UpcomingContext: collectUpcomingAfter(units, i, 3),
					FeedbackNotes:   feedbackNotes,
					RejectedDrafts:  rejectedDrafts,
				})
				if st.color {
					_, _ = fmt.Fprint(stderr, "\r\x1b[2K")
				} else {
					_, _ = fmt.Fprintln(stderr)
				}
				if err != nil {
					return fmt.Errorf("propose unit %d: %w", i+1, err)
				}

				fmt.Fprintf(stderr, "%s\n",
					st.dim(fmt.Sprintf("  model: %s · scorer: %s · rules: %d · pairs: %d",
						res.WriterModel, res.ScorerModel, res.UsedRulesCount, res.UsedPairsCount)),
				)

				for idx, opt := range res.Options {
					angle := ""
					if opt.Angle != "" {
						angle = " " + st.dim("["+opt.Angle+"]")
					}
					fmt.Fprintf(stderr, "\n  %s %s%s\n%s\n",
						st.bold(fmt.Sprintf("[%d]", idx+1)),
						st.scoreBadge(opt.Score, opt.Tags),
						angle,
						indentLines(opt.Text, "      "),
					)
				}
				needsGenerate = false
			}

			promptHint := "[1]"
			if len(res.Options) > 1 {
				promptHint = fmt.Sprintf("[1-%d]", len(res.Options))
			}
			fmt.Fprintf(stderr, "\n%s ",
				st.cyan(fmt.Sprintf("Pick %s, type feedback, or e=edit w=own m=more k=keep ?=help [1]:", promptHint)),
			)

			line, readErr := reader.ReadString('\n')
			if readErr != nil && len(line) == 0 {
				fmt.Fprintln(stderr, st.dim("\n  EOF reached; finishing with accepted units."))
				goto done
			}
			input := strings.TrimSpace(line)

			// 1. Default Enter or numeric choice (guard out-of-range digits so they never become learned rules).
			if input == "" {
				input = "1"
			}
			if choiceNum, convErr := strconv.Atoi(input); convErr == nil {
				if choiceNum < 1 || choiceNum > len(res.Options) {
					fmt.Fprintf(stderr, st.red("  Invalid option %d; pick %s, type feedback, or ? for help.\n"), choiceNum, promptHint)
					continue
				}
				picked := res.Options[choiceNum-1]
				accepted[i] = picked.Text
				hasAccepted[i] = true

				// Record implicit preference if user picked a non-top option.
				if choiceNum > 1 {
					var rejected []string
					for idx, opt := range res.Options {
						if idx != choiceNum-1 {
							rejected = append(rejected, opt.Text)
						}
					}
					if lr, err := eng.LearnFromChoice(ctx, picked.Text, rejected, docType); err == nil {
						learnedRulesSession += len(lr.AddedRules)
						if lr.SavedGoldenPair {
							choicePairsSession++
						}
						printLearnNote(stderr, st, lr)
					}
				}

				_ = eng.Store.RecordEvent(voice.UnitEvent{
					DocType:        docType,
					UnitMode:       string(unitMode),
					Rounds:         rounds,
					FirstTryAccept: rounds == 1 && choiceNum == 1,
					PickedRank:     choiceNum,
					EditRatio:      0,
					DecisionScore:  picked.DecisionScore,
				})
				i++
				break
			}

			// 2. Edit/own-phrasing commands: e, e2, e <text> [| <reason>], ed, w, w <text> [| <reason>].
			if editMode, optIdx, inlineText, inlineReason, learnMode, ok := parseEditCommand(input); ok {
				if optIdx < 1 || optIdx > len(res.Options) {
					fmt.Fprintf(stderr, st.red("  Invalid option %d for edit; pick %s.\n"), optIdx, promptHint)
					continue
				}
				base := res.Options[optIdx-1].Text
				var edited string
				var editErr error
				switch {
				case inlineText != "":
					edited = inlineText
				case editMode == "write":
					if unitMode == voice.UnitParagraph && isTTYReader(stdin) {
						edited, editErr = editInExternalEditor("")
					} else {
						_, _ = fmt.Fprintln(stderr, st.dim("  Write your own phrasing (optional `| reason` or `| content`, blank to cancel):"))
						_, _ = fmt.Fprint(stderr, st.cyan("  > "))
						rawEdit, rErr := reader.ReadString('\n')
						if rErr != nil && len(rawEdit) == 0 {
							editErr = rErr
						} else {
							edited, inlineReason, learnMode = splitInlineReason(strings.TrimSpace(rawEdit))
						}
					}
				case editMode == "editor" || (unitMode == voice.UnitParagraph && isTTYReader(stdin)):
					edited, editErr = editInExternalEditor(base)
				default:
					_, _ = fmt.Fprintf(stderr, st.dim("  Editing [%d] (optional `| reason` or `| content`, blank to cancel):\n"), optIdx)
					_, _ = fmt.Fprint(stderr, st.cyan("  > "))
					rawEdit, rErr := reader.ReadString('\n')
					if rErr != nil && len(rawEdit) == 0 {
						editErr = rErr
					} else {
						edited, inlineReason, learnMode = splitInlineReason(strings.TrimSpace(rawEdit))
					}
				}
				if editErr != nil {
					fmt.Fprintf(stderr, st.red("  Edit failed: %v\n"), editErr)
					continue
				}
				if edited == "" || edited == strings.TrimSpace(base) {
					fmt.Fprintln(stderr, st.dim("  Edit cancelled (unchanged)."))
					continue
				}
				accepted[i] = edited
				hasAccepted[i] = true
				lr := learnEditInteractive(ctx, eng, reader, stderr, st, base, edited, docType, inlineReason, learnMode)
				learnedRulesSession += len(lr.AddedRules)
				if lr.SavedGoldenPair {
					goldenEditsSession++
				}
				_ = eng.Store.RecordEvent(voice.UnitEvent{
					DocType:        docType,
					UnitMode:       string(unitMode),
					Rounds:         rounds,
					FirstTryAccept: false,
					PickedRank:     0,
					EditRatio:      voice.WordEditRatio(base, edited),
					DecisionScore:  res.Options[optIdx-1].DecisionScore,
				})
				i++
				goto nextUnit
			}

			lower := strings.ToLower(input)
			switch lower {
			case "?":
				printInteractiveHelp(stderr, st)
				continue

			case "q", "quit":
				goto done

			case "s", "skip":
				hasAccepted[i] = false
				accepted[i] = ""
				i++
				goto nextUnit

			case "k", "keep":
				accepted[i] = u.Original
				hasAccepted[i] = true
				lr := learnEditInteractive(ctx, eng, reader, stderr, st, res.Options[0].Text, u.Original, docType, "", engine.LearnModeAuto)
				learnedRulesSession += len(lr.AddedRules)
				if lr.SavedGoldenPair {
					goldenEditsSession++
				}
				_ = eng.Store.RecordEvent(voice.UnitEvent{
					DocType:        docType,
					UnitMode:       string(unitMode),
					Rounds:         rounds,
					FirstTryAccept: false,
					PickedRank:     0,
					EditRatio:      voice.WordEditRatio(res.Options[0].Text, u.Original),
					DecisionScore:  res.Options[0].DecisionScore,
				})
				i++
				goto nextUnit

			case "b", "back":
				if i > 0 {
					i--
					goto nextUnit
				}
				fmt.Fprintln(stderr, st.dim("  Already on unit 1."))
				continue

			case "m", "more", "r", "retry":
				for _, opt := range res.Options {
					rejectedDrafts = append(rejectedDrafts, opt.Text)
				}
				needsGenerate = true
				continue

			case "u", "unit":
				if unitMode == voice.UnitParagraph {
					unitMode = voice.UnitLine
				} else {
					unitMode = voice.UnitParagraph
				}
				newTail := voice.ConvertUnits(units[i:], unitMode)
				units = append(units[:i], newTail...)
				newAcc := make([]string, len(units))
				newHas := make([]bool, len(units))
				copy(newAcc, accepted[:i])
				copy(newHas, hasAccepted[:i])
				accepted = newAcc
				hasAccepted = newHas
				fmt.Fprintf(stderr, st.dim("  Switched remaining units to %s mode (%d remaining).\n"), unitMode, len(units)-i)
				goto nextUnit

			default:
				// Any freeform text is treated as immediate feedback!
				fb := strings.TrimSpace(strings.TrimPrefix(input, "f:"))
				fb = strings.TrimSpace(strings.TrimPrefix(fb, "f "))
				if fb == "" {
					continue
				}
				feedbackNotes = append(feedbackNotes, fb)
				for _, opt := range res.Options {
					rejectedDrafts = append(rejectedDrafts, opt.Text)
				}
				if lr, err := eng.LearnFromFeedback(ctx, fb, docType, res.Options[0].Text); err == nil {
					learnedRulesSession += len(lr.AddedRules)
					printLearnNote(stderr, st, lr)
				}
				needsGenerate = true
				continue
			}
		}
	nextUnit:
	}

done:
	finalText := voice.JoinByParagraph(units, accepted, hasAccepted, unitMode)
	if finalText == "" {
		fmt.Fprintln(stderr, st.dim("\nNo units accepted."))
		return nil
	}

	if cfg.outPath != "" {
		if err := os.WriteFile(cfg.outPath, []byte(finalText+"\n"), 0o644); err != nil {
			return fmt.Errorf("write %s: %w", cfg.outPath, err)
		}
		fmt.Fprintf(stderr, "\n%s %s\n", st.green("Saved to"), cfg.outPath)
	}

	fmt.Fprintf(stderr, "\n%s\n", st.bold("─── Final Text ───"))
	fmt.Fprintln(stdout, finalText)

	stats := eng.Store.Stats()
	sessionParts := []string{fmt.Sprintf("+%d rules", learnedRulesSession)}
	if goldenEditsSession > 0 {
		sessionParts = append(sessionParts, fmt.Sprintf("+%d golden edits", goldenEditsSession))
	}
	if choicePairsSession > 0 {
		sessionParts = append(sessionParts, fmt.Sprintf("+%d choice pairs", choicePairsSession))
	}
	fmt.Fprintf(stderr, "\n%s\n",
		st.dim(fmt.Sprintf("Session: %s · Overall: %d units, %.0f%% first-try accept, %.2f avg rounds/unit",
			strings.Join(sessionParts, ", "), stats.TotalUnits, stats.FirstTryAcceptRate*100, stats.AvgRoundsPerUnit)),
	)
	if learnedRulesSession > 0 || goldenEditsSession > 0 || choicePairsSession > 0 {
		fmt.Fprintf(stderr, "%s\n", st.dim("Tip: run `voicetune sync"+voiceFlagHint(cfg.voiceDir)+"` whenever you want to fold learned rules into your voice skill/profile."))
	}
	return nil
}

// splitInlineReason splits an optional trailing `| <reason>` or `| content` annotation from inline edit text.
func splitInlineReason(raw string) (text, reason string, mode engine.LearnMode) {
	trimmed := strings.TrimSpace(raw)
	idx := strings.LastIndex(trimmed, " | ")
	if idx <= 0 {
		return trimmed, "", engine.LearnModeAuto
	}
	left := strings.TrimSpace(trimmed[:idx])
	right := strings.TrimSpace(trimmed[idx+3:])
	if left == "" || right == "" {
		return trimmed, "", engine.LearnModeAuto
	}
	switch strings.ToLower(right) {
	case "content", "skip", "nolearn", "none":
		return left, "", engine.LearnModeSkip
	case "learn", "force":
		return left, "", engine.LearnModeForce
	default:
		return left, right, engine.LearnModeForce
	}
}

// learnEditInteractive runs LearnFromEditWithMode and asks a quick clarifying question when an edit
// diverges heavily without a reason so one-off content rewrites do not turn into permanent style rules.
func learnEditInteractive(
	ctx context.Context,
	eng *engine.Engine,
	reader *bufio.Reader,
	stderr io.Writer,
	st styler,
	base, edited, docType, reason string,
	mode engine.LearnMode,
) engine.LearnResult {
	lr, err := eng.LearnFromEditWithMode(ctx, base, edited, docType, reason, mode)
	if err != nil {
		return engine.LearnResult{}
	}
	if lr.SkippedLearning {
		fmt.Fprintf(stderr, "  %s\n", st.dim("Learning skipped (content-only change)."))
		return lr
	}
	if lr.NeedsClarification {
		fmt.Fprintf(stderr, "  %s ",
			st.cyan(fmt.Sprintf("Changed a lot (%.0f%% diff) — why? [Enter=content only, type reason to learn, l=learn from diff]:", lr.EditRatio*100)),
		)
		ansLine, readErr := reader.ReadString('\n')
		if readErr != nil && len(ansLine) == 0 {
			fmt.Fprintf(stderr, "  %s\n", st.dim("Learning skipped (content-only change)."))
			return engine.LearnResult{EditRatio: lr.EditRatio, SkippedLearning: true}
		}
		ans := strings.TrimSpace(ansLine)
		switch strings.ToLower(ans) {
		case "", "content", "skip", "n", "no":
			fmt.Fprintf(stderr, "  %s\n", st.dim("Learning skipped (content-only change)."))
			return engine.LearnResult{EditRatio: lr.EditRatio, SkippedLearning: true}
		case "l", "learn":
			lr2, err2 := eng.LearnFromEditWithMode(ctx, base, edited, docType, "", engine.LearnModeForce)
			if err2 == nil {
				printLearnNote(stderr, st, lr2)
				return lr2
			}
			return engine.LearnResult{}
		default:
			lr2, err2 := eng.LearnFromEditWithMode(ctx, base, edited, docType, ans, engine.LearnModeForce)
			if err2 == nil {
				printLearnNote(stderr, st, lr2)
				return lr2
			}
			return engine.LearnResult{}
		}
	}
	printLearnNote(stderr, st, lr)
	return lr
}

// parseEditCommand parses e, e2, e 2, e <text> [| <reason>], edit, ed, w, w <text> [| <reason>].
func parseEditCommand(input string) (mode string, optIdx int, inlineText, reason string, learnMode engine.LearnMode, ok bool) {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return "", 0, "", "", engine.LearnModeAuto, false
	}
	fields := strings.Fields(trimmed)
	head := strings.ToLower(fields[0])

	switch head {
	case "w", "own", "write":
		if len(fields) == 1 {
			return "write", 1, "", "", engine.LearnModeAuto, true
		}
		rest := strings.TrimSpace(trimmed[len(fields[0]):])
		text, rsn, lm := splitInlineReason(rest)
		return "write", 1, text, rsn, lm, true
	case "e", "edit":
		if len(fields) == 1 {
			return "edit", 1, "", "", engine.LearnModeAuto, true
		}
		if len(fields) == 2 {
			if n, err := strconv.Atoi(fields[1]); err == nil {
				return "edit", n, "", "", engine.LearnModeAuto, true
			}
		}
		// Inline edit text: `e My revised sentence here [| reason]`
		rest := strings.TrimSpace(trimmed[len(fields[0]):])
		text, rsn, lm := splitInlineReason(rest)
		return "edit", 1, text, rsn, lm, true
	case "ed", "editor":
		if len(fields) == 1 {
			return "editor", 1, "", "", engine.LearnModeAuto, true
		}
		if len(fields) == 2 {
			if n, err := strconv.Atoi(fields[1]); err == nil {
				return "editor", n, "", "", engine.LearnModeAuto, true
			}
		}
		return "", 0, "", "", engine.LearnModeAuto, false
	}

	// Compact forms: e2, ed2
	if len(fields) == 1 {
		if strings.HasPrefix(head, "ed") && len(head) > 2 {
			if n, err := strconv.Atoi(head[2:]); err == nil {
				return "editor", n, "", "", engine.LearnModeAuto, true
			}
		}
		if strings.HasPrefix(head, "e") && len(head) > 1 {
			if n, err := strconv.Atoi(head[1:]); err == nil {
				return "edit", n, "", "", engine.LearnModeAuto, true
			}
		}
	}
	return "", 0, "", "", engine.LearnModeAuto, false
}

func collectAcceptedBefore(accepted []string, has []bool, limit int) []string {
	var out []string
	for k := 0; k < limit && k < len(accepted); k++ {
		if has[k] && strings.TrimSpace(accepted[k]) != "" {
			out = append(out, accepted[k])
		}
	}
	return out
}

func collectUpcomingAfter(units []voice.Unit, currentIdx, maxCount int) []string {
	var out []string
	for k := currentIdx + 1; k < len(units) && len(out) < maxCount; k++ {
		if t := strings.TrimSpace(units[k].Original); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func printLearnNote(w io.Writer, st styler, lr engine.LearnResult) {
	var parts []string
	for _, r := range lr.AddedRules {
		parts = append(parts, fmt.Sprintf("+rule: %q", r.Text))
	}
	for _, r := range lr.ReinforcedRules {
		parts = append(parts, fmt.Sprintf("reinforced x%d: %q", r.Reinforcements, r.Text))
	}
	if len(lr.AvoidedPhrases) > 0 {
		parts = append(parts, "avoid: "+strings.Join(lr.AvoidedPhrases, ", "))
	}
	if lr.SavedGoldenPair && len(parts) == 0 {
		parts = append(parts, "saved preference pair")
	}
	if len(parts) > 0 {
		fmt.Fprintf(w, "  %s\n", st.green("Learned: "+strings.Join(parts, " · ")))
	}
}

func printInteractiveHelp(w io.Writer, st styler) {
	fmt.Fprintln(w, st.dim(`
  Shortcuts:
    Enter / 1-5              Accept that option (picking 2+ also teaches your preference)
    <any text>               Give feedback directly (e.g. "shorter", "less formal", "drop 'however'")
    e / e2 / e <text>        Edit option 1 (or 2); append `+"`| <reason>`"+` to explain why or `+"`| content`"+` to skip learning
    w / w <text> [| reason]  Write your own phrasing when none of the options fit (`+"`| content`"+` skips learning)
    ed / ed2                 Open option 1 (or 2) in $EDITOR
    m                        Generate fresh options avoiding previous ones
    k                        Keep original source text as-is
    u                        Switch remaining units between paragraph and line mode
    b / s / q                Back one unit / skip unit / finish & print accepted text`))
}

func editInExternalEditor(initial string) (string, error) {
	editor := strings.TrimSpace(os.Getenv("VISUAL"))
	if editor == "" {
		editor = strings.TrimSpace(os.Getenv("EDITOR"))
	}
	if editor == "" {
		editor = "vi"
	}
	tmp, err := os.CreateTemp("", "voicetune-edit-*.md")
	if err != nil {
		return "", err
	}
	path := tmp.Name()
	defer func() { _ = os.Remove(path) }()

	if _, err := tmp.WriteString(strings.TrimSpace(initial) + "\n"); err != nil {
		_ = tmp.Close()
		return "", err
	}
	_ = tmp.Close()

	parts := strings.Fields(editor)
	cmd := exec.Command(parts[0], append(parts[1:], path)...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return "", err
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

func readMultilineIdea(r *bufio.Reader) (string, error) {
	var lines []string
	blankRun := 0
	for {
		line, err := r.ReadString('\n')
		if len(line) > 0 {
			trimmed := strings.TrimRight(line, "\r\n")
			if strings.TrimSpace(trimmed) == "" {
				blankRun++
				if blankRun >= 2 && len(lines) > 0 {
					break
				}
			} else {
				blankRun = 0
			}
			lines = append(lines, trimmed)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return "", err
		}
	}
	return strings.TrimSpace(strings.Join(lines, "\n")), nil
}

func parseUnitMode(s string) (voice.UnitMode, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "p", "para", "paragraph", "paragraphs":
		return voice.UnitParagraph, nil
	case "l", "line", "lines", "sentence", "sentences":
		return voice.UnitLine, nil
	default:
		return "", fmt.Errorf("invalid --unit %q (use paragraph or line)", s)
	}
}
