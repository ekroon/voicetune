package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/ekroon/voicetune/internal/copilot"
	"github.com/ekroon/voicetune/internal/engine"
	"github.com/ekroon/voicetune/internal/mcp"
	"github.com/ekroon/voicetune/internal/voice"
)

// Run dispatches CLI subcommands and returns the process exit code.
func Run(args []string, version string, stdin io.Reader, stdout, stderr io.Writer) int {
	globalFlags, remaining := extractGlobalFlags(args)
	if len(remaining) == 0 {
		if err := runDraft(globalFlags, stdin, stdout, stderr); err != nil {
			_, _ = fmt.Fprintf(stderr, "error: %v\n", err)
			return 1
		}
		return 0
	}

	cmd := remaining[0]
	rest := append(append([]string(nil), globalFlags...), remaining[1:]...)

	var err error
	switch cmd {
	case "-h", "--help", "help":
		printRootUsage(stdout)
		return 0
	case "-v", "--version", "version":
		_, _ = fmt.Fprintf(stdout, "voicetune %s\n", version)
		return 0
	case "draft", "d":
		err = runDraft(rest, stdin, stdout, stderr)
	case "feedback", "fb":
		err = runFeedback(rest, stdout, stderr)
	case "rules":
		err = runRules(rest, stdout, stderr)
	case "score":
		err = runScore(rest, stdin, stdout, stderr)
	case "sync":
		err = runSync(rest, stdin, stdout, stderr)
	case "stats":
		err = runStats(rest, stdout, stderr)
	case "doctor":
		err = runDoctor(rest, version, stdout, stderr)
	case "upgrade", "update":
		err = runUpgrade(rest, version, stdout, stderr)
	case "init":
		err = runInit(rest, stdout, stderr)
	case "mcp":
		err = runMCP(rest, version, stdin, stdout, stderr)
	default:
		if strings.HasPrefix(cmd, "-") {
			_, _ = fmt.Fprintf(stderr, "unknown flag or command: %s\n\n", cmd)
			printRootUsage(stderr)
			return 2
		}
		if suggestion := closestCommand(cmd); suggestion != "" {
			_, _ = fmt.Fprintf(stderr, "unknown command %q (did you mean %q?)\nTo draft text starting with that word, run: voicetune draft %q\n", cmd, suggestion, strings.Join(remaining, " "))
			return 2
		}
		// Treat a direct sentence (e.g. `voicetune "Quick Slack note..."`) as `voicetune draft ...`.
		err = runDraft(append(append([]string(nil), globalFlags...), remaining...), stdin, stdout, stderr)
	}

	if err != nil {
		_, _ = fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	return 0
}

func printRootUsage(w io.Writer) {
	_, _ = fmt.Fprint(w, `voicetune — draft in your writing voice, learn from feedback, and tune voice skills/agents

Usage:
  voicetune draft [flags] [text...]    Step line-by-line or paragraph-by-paragraph with live learning
  voicetune feedback [flags] <note>    Log a writing-style preference directly
  voicetune rules [list|add|rm|clear]  Inspect or manage learned style rules
  voicetune score [flags] [text...]    Score text against your voice profile + learned rules
  voicetune sync [flags]               Preview or apply learned rules back into your voice skill/agent
  voicetune stats [--json]             Show convergence metrics (first-try accept rate, rounds/unit)
  voicetune doctor [--json]            Check Copilot API auth, Decisions API, version, and detected voice profile
  voicetune upgrade [--check] [--force] Download and install the latest verified GitHub Release
  voicetune init [dir]                 Create a starter generic voice profile directory
  voicetune mcp [--voice dir]          Run the MCP server over stdio

Quick examples:
  voicetune draft -u paragraph -n 3 -f rough-notes.md
  voicetune draft -u line -n 1 "Tell the team we flipped the flag for 5 mins"
  voicetune feedback --type slack "Keep Slack updates under 3 lines with TL;DR at the end"
  voicetune sync --skill --agent
  voicetune mcp
`)
}

func buildEngine(voiceDir, model string) (*engine.Engine, error) {
	prof, err := voice.Discover(voiceDir)
	if err != nil {
		return nil, err
	}
	store, err := voice.OpenStore(prof)
	if err != nil {
		return nil, err
	}
	client := copilot.NewClient()
	return engine.New(client, prof, store, model), nil
}

func runMCP(args []string, version string, stdin io.Reader, stdout, stderr io.Writer) error {
	var voiceDir, model string
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: voicetune mcp [--voice <dir>] [--model <model>]")
		fmt.Fprintln(stderr, "\nRuns the voicetune MCP server over stdio (newline-delimited or Content-Length JSON-RPC).")
		fs.PrintDefaults()
	}
	fs.StringVar(&voiceDir, "voice", "", "path to voice directory")
	fs.StringVar(&model, "model", "", "Copilot model ID override")
	if err := parseInterleaved(fs, args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected mcp argument %q", fs.Arg(0))
	}
	eng, err := buildEngine(voiceDir, model)
	if err != nil {
		return err
	}
	srv := mcp.NewServer(eng, version)
	reexecArgs := []string{"mcp"}
	if voiceDir != "" {
		reexecArgs = append(reexecArgs, "--voice", voiceDir)
	}
	if model != "" {
		reexecArgs = append(reexecArgs, "--model", model)
	}
	srv.ReexecArgs = reexecArgs
	return srv.Serve(context.Background(), stdin, stdout)
}
