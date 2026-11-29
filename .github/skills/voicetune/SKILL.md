---
name: voicetune
description: Use voicetune to write or rewrite text in the user's personal voice, provide style feedback, and promote learned preferences into their voice profile.
---

# Voicetune

Use the voicetune MCP tools whenever the user asks for writing in their personal voice. The voicetune repository owns these usage instructions; the selected voice directory supplies voice data such as a profile and writing samples.

## Choose a tool

- Use `voice_start_session` for a multi-paragraph draft or line-by-line writing workflow. Keep its `session_id` for follow-up feedback.
- Use `voice_rewrite` for a whole-document rewrite in one request, with substantial context: purpose, audience, document type, background, facts to preserve, constraints, length, format, or a requested number of options. Each option is a complete document, not just the first paragraph.
- Use `voice_propose` for a quick rewrite or a single passage with only light guidance.
- Use `voice_score` when the user asks how closely text matches their voice without asking for a rewrite.
- Use `voice_status` to inspect the active voice profile and learning state.

## Give rewrite context safely

For `voice_rewrite`, provide the source text or notes separately from background context. Specify a useful `doc_type` (`adr`, `technical`, `discussion`, `github-issue`, `status-update`, `slack`, `proposal`, or `general`), the purpose and audience, and any required format, length, constraints, or facts/terms/code to preserve.

Background context is grounding, not copy to include in the result. List content that must appear under `preserve`; don't put it only in background context. Ask for the appropriate output format and enough distinct options for the user to choose from. Do not add facts that are absent from the source, explicit preservation requirements, and applicable background.

## Learn from the user's choices

When the user picks an option, critiques its wording or tone, asks for a revision, or provides their own phrasing, call `voice_feedback` so the preference can be learned. Use the active `session_id` when available; otherwise send the relevant proposal and edited/custom text as a standalone feedback request. Include the user's reason when they explain a change. If a response requests clarification for a large unexplained edit, ask whether it was a content/scope change or a reusable style preference before resolving it.

Use `learn_mode="skip"` for a content-only change, not a style preference. Resolve a pending clarification with `action="clarify"`, its `pending_edit_id`, and `learn_mode="skip"` or `"force"` with the user's reason. Use `voice_rules` to inspect or manage learned rules; do not treat task-specific background as a reusable preference.

## Sync learned preferences

When the user wants learned preferences promoted into voice data, preview with `voice_sync_profile` using `apply=false`. Show the proposed changes and apply the returned `plan_id` only after the user confirms. Sync may update the voice profile and optionally save an accepted writing sample. It does not write or update skills or agent instructions; those instructions belong with voicetune, not in the voice-data directory.
