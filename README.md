# voicetune

CLI + MCP server for drafting in your own writing voice, learning from your feedback and edits, and syncing improvements back into your voice skill/agent (such as `my-voice`). Uses the GitHub Copilot API (chat/responses, Decisions API reranking, and embeddings).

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
voicetune sync          # preview diff for voice-profile.md, SKILL.md, *.agent.md
voicetune sync --apply  # write changes
voicetune init ./voice  # create a generic voice directory for anyone else
```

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

Tools: `voice_status`, `voice_start_session`, `voice_propose`, `voice_feedback`, `voice_score`, `voice_rules`, `voice_sync_skill`.

## Auth & voice detection

- **Auth**: Uses `VOICETUNE_TOKEN` / `COPILOT_TOKEN` / `GH_TOKEN`, `gh auth token`, or `~/.config/github-copilot/apps.json` automatically.
- **Voice profile**: Auto-detects `--voice <dir>`, `VOICETUNE_VOICE_DIR`, an installed Copilot voice plugin (resolving its writable git checkout when available), or `~/.config/voicetune/voices/default`.
