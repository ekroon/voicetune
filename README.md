# voicetune

CLI + MCP server for drafting in your own writing voice, learning from your feedback and edits, and syncing improvements back into your voice profile (such as `my-voice`). Uses the GitHub Copilot API (chat/responses, Decisions API reranking, and embeddings).

## Install

From the latest GitHub Release (downloads prebuilt binary + verifies SHA-256; works with `gh` auth on private repos):

```bash
./install.sh
```

Or build from source:

```bash
go install github.com/ekroon/voicetune@latest
```

Verify auth and voice auto-detection:

```bash
voicetune doctor
```

## Quick start

Draft paragraph-by-paragraph with 3 ranked options:

```bash
voicetune draft -f notes.md
```

Draft line-by-line with 1 option (press Enter to accept, `e` to edit, or type feedback directly):

```bash
voicetune draft -u line -n 1 "Tell the team we flipped the feature flag for 5 mins to see what breaks"
```

During interactive drafting, type:
- `1`-`5` (or `Enter`) — pick an option
- any text — give feedback; `voicetune` learns the preference and regenerates immediately
- `e` / `e2` / `e <text>` / `ed` — edit option 1 (or 2) inline or in `$EDITOR` (append `| <reason>` to explain why or `| content` to skip learning)
- `w` / `w <text> [| reason]` — write your own phrasing when none of the options fit (`| content` marks a content-only change)
- `m` — more options, `k` — keep original, `u` — switch paragraph/line mode, `b` — back, `s` — skip, `q` — finish

## Other commands

```bash
voicetune feedback --type slack "Keep Slack updates under 3 lines"
voicetune score "Your draft text here"
voicetune rules list
voicetune stats
voicetune sync          # preview learned updates to voice-profile.md
voicetune sync --apply  # write changes
voicetune init ./voice  # create a generic voice directory for anyone else
```

For Copilot agents, use the repository's [voicetune skill](.github/skills/voicetune/SKILL.md). It documents when and how to use the MCP tools; voice directories contain profile data and writing samples, not usage instructions.

Release archives include the skill at `skills/voicetune/SKILL.md`. To use it in other repositories, copy that directory (or `.github/skills/voicetune` from a checkout) to `~/.copilot/skills/voicetune`.

## MCP server

Add to `~/.copilot/mcp-config.json` (use the full binary path such as `/Users/<you>/go/bin/voicetune` if not on the GUI app's `PATH`):

```json
{
  "mcpServers": {
    "voicetune": {
      "type": "local",
      "command": "voicetune",
      "args": ["mcp"],
      "tools": ["*"]
    }
  }
}
```

Tools: `voice_status`, `voice_start_session`, `voice_propose`, `voice_rewrite`, `voice_feedback`, `voice_score`, `voice_rules`, `voice_sync_profile`.

### Whole-document rewriting

`voice_rewrite` accepts a complete multi-paragraph document or notes in `source` and returns a complete rewrite per option. Unlike paragraph-by-paragraph sessions, it preserves the whole document's structure and code blocks unless an explicit length/format requirement requests a different shape. Its output budget scales with the source and option count (up to 32,768 tokens); API-reported truncation and invalid JSON are errors, not partial successful drafts.

```json
{
  "source": "## Context\n\nThe example app needs local storage.\n\n## Decision\n\nUse SQLite.\n\n## Consequences\n\nKeep migrations explicit.",
  "doc_type": "adr",
  "purpose": "Record a durable storage decision",
  "audience": "Engineers maintaining the example app",
  "background_context": "Readers know SQL already. This context is not part of the document.",
  "preserve": ["SQLite", "Keep migrations explicit"],
  "constraints": ["No new facts"],
  "format": "Markdown with the existing sections",
  "options_count": 2
}
```

Keep background separate from content that must appear. `preserve` carries facts, terms, code, or wording to retain; `purpose`, `audience`, `constraints`, `length`, and `format` give additional guidance. If a document exceeds the model's output/context limits, shorten it or use a drafting session.

### Voice data and migration

Point `--voice` or `VOICETUNE_VOICE_DIR` at the writable voice-data directory. It contains `voice-profile.md` (or `references/voice-profile.md`) and optional `writing-samples/*.md`. Plugin-shaped `skills/<name>/references/voice-profile.md` and `skills/<name>/writing-samples/*.md` remain supported.

Legacy `SKILL.md` and agent files remain readable during migration, but sync no longer writes them. Integrate their reusable voice preferences into the profile, then remove those usage instructions from the voice-data repository. `voice_sync_profile` replaces `voice_sync_skill` without an alias; CLI sync no longer accepts `--skill` or `--agent`. Old cached sync plans targeting instruction files must be previewed again.

Learned rules, edit pairs, and convergence events persist in `<ConfigDir>/profiles/<profile-id>/memory.json`, with embeddings in `embeddings.json`; these are local voicetune state, not files in the voice-data repository. ConfigDir uses `VOICETUNE_CONFIG_DIR`, then `$XDG_CONFIG_HOME/voicetune`, then `~/.config/voicetune`. Sync writes the resolved profile and an explicitly supplied sample. Evals in a voice-data repository are not read or written by voicetune.

## Auth & voice detection

- **Auth**: Uses `VOICETUNE_TOKEN` / `COPILOT_TOKEN` / `GH_TOKEN`, `gh auth token`, or `~/.config/github-copilot/apps.json` automatically.
- **Voice profile**: Auto-detects `--voice <dir>`, `VOICETUNE_VOICE_DIR`, an installed Copilot voice plugin (resolving its writable git checkout when available), or `~/.config/voicetune/voices/default`.
