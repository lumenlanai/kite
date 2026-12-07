# Codex tool authorization protocol fixture

- Source: Codex CLI 0.166.0. The fixture combines the client's exported form request and response schemas with constructed request and cancel messages.
- Processing: The exported schemas are unchanged. The request uses public tool approval metadata and synthetic values.
- Used by: Tests for Codex protocol requests check that the authorization payload, including tool metadata, can drive the web card without terminal screen data.
- Re-recording: Generate JSON schemas with `codex app-server generate-json-schema --out <dir>` and construct request and cancel fixtures using the exported form envelope and the corresponding public approval metadata.
