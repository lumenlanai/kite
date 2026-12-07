package wire

import "encoding/json"

// CapConversationToolsV1 is acknowledged when the relay offers conversation tools.
const CapConversationToolsV1 = "conversation.tools.v1"

// MethodConversationToolsList returns the tools offered to a specific conversation.
const MethodConversationToolsList = "kite_conversation_tools_list"

type ConversationTools struct {
	Rev   string            `json:"rev"`
	Tools []json.RawMessage `json:"tools"`
}
