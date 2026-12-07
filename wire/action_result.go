package wire

// DefaultActionResultMaxBytes is the shared defensive ceiling used by the real
// worker MCP ingress and the relay result transport unless a deployment sets a
// different relay-side limit explicitly.
const DefaultActionResultMaxBytes int64 = 64 << 20

// ActionResultContentType is signed by OSS and therefore must be byte-for-byte identical
// when relay mints upload coordinates and daemon performs the PUT.
const ActionResultContentType = "application/json"
