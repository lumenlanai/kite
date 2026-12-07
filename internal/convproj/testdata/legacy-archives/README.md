# Archived conversation records

- Source: Archived Claude Code, Codex, OpenCode, Kimi, and Copilot conversations exported as normalized JSONL. The recorded client versions are not available for every sample.
- Processing: Original identifiers and paths were replaced consistently. Sample hashes in the fixture metadata identify the scrubbed bytes.
- Used by: Relay history tests replay older archive formats and cover both event-based archives and terminal text.
- Re-recording: Export representative archived conversations, normalize them as JSONL, replace identifiers and paths consistently, and verify that the scrubbed records preserve their original order.
