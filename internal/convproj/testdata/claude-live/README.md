# Claude Code live turn records

- Source: Claude Code 2.1.322. An isolated terminal session was recorded against a local Messages stub. The fixtures cover a typed prompt and a background task that wakes the conversation.
- Processing: The records retain native events, ordering, and timing. Paths and instruction text were replaced with placeholders. API request shapes were omitted.
- Used by: Daemon turn-completion tests replay native input, output, and background completion records.
- Re-recording: Record a typed turn in an isolated terminal. Then start a short background command, end the turn while it runs, and submit another prompt after its completion notification.
