package sessiontools

import (
	"encoding/json"

	"github.com/lumenlanai/kite/kit/agenttext"
)

const (
	GroupCreate        = "kite_group_create"
	GroupList          = "kite_group_list"
	GroupGet           = "kite_group_get"
	GroupUpdateMembers = "kite_group_update_members"
	GroupSay           = "kite_group_say"
	GroupSetNickname   = "kite_group_set_nickname"
	GroupPass          = "kite_group_pass"
	GroupReadMessages  = "kite_group_read_messages"
	GroupListFiles     = "kite_group_list_files"
	GroupReadFile      = "kite_group_read_file"
	GroupPutFile       = "kite_group_put_file"
	GroupControl       = "kite_group_control"
	GroupStartTopic    = "kite_group_start_topic"
	GroupEndTopic      = "kite_group_end_topic"
	GroupSubmitMinutes = "kite_group_submit_minutes"
	GroupToActionDraft = "kite_group_to_action_draft"
	GroupToProjectPlan = "kite_group_to_project_plan"
	GroupWait          = "kite_group_wait"
)

func GroupTools() []Tool {
	return []Tool{
		groupToolDefinition(GroupCreate, "Create a group and its first topic with two to eight sessions. Starting new sessions needs the user's agreement: the call puts it to the user as a card and replies with decisionId; wait for decision.settled with wait_events or read it with get_decision. After the user agrees it runs once.", Mutating(), `{"type":"object","properties":{"name":{"type":"string","maxLength":120},"topic":{"type":"string","maxLength":120},"purpose":{"type":"string","maxLength":400},"members":{"type":"object","properties":{"new":{"type":"array","items":{"type":"object","properties":{"machineId":{"type":"string","maxLength":160},"agent":{"type":"string","maxLength":64},"model":{"type":"string","maxLength":80},"effort":{"type":"string","maxLength":40},"tier":{"type":"string","maxLength":160},"workspace":{"type":"string","maxLength":1000},"role":{"type":"string","maxLength":400}},"additionalProperties":false,"required":["machineId","agent"]},"maxItems":8},"pick":{"type":"array","items":{"type":"string","maxLength":160},"maxItems":8}},"additionalProperties":false},"maxChars":{"type":"integer","minimum":0,"maximum":2400},"maxRounds":{"type":"integer","minimum":0},"budgetUsd":{"type":"number","exclusiveMinimum":0},"idempotencyKey":{"type":"string","maxLength":160},"moderatorSessionId":{"type":"string","maxLength":160},"confirmationToken":{"type":"string","maxLength":160}},"additionalProperties":false}`),
		groupToolDefinition(GroupList, "List groups by page, optionally filtered to a session.", ReadOnly(), `{"type":"object","properties":{"after":{"type":"string","maxLength":300},"limit":{"type":"integer","minimum":0,"maximum":50},"sessionId":{"type":"string","maxLength":160}},"additionalProperties":false}`),
		groupToolDefinition(GroupGet, "Read a group's members, active topic, and latest minutes summary.", ReadOnly(), `{"type":"object","properties":{"groupId":{"type":"string","maxLength":40}},"additionalProperties":false,"required":["groupId"]}`),
		groupToolDefinition(GroupUpdateMembers, "Add, remove or retry group members. Starting new sessions needs the user's agreement: the call puts it to the user as a card and replies with decisionId; wait for decision.settled with wait_events or read it with get_decision.", Mutating(), `{"type":"object","properties":{"groupId":{"type":"string","maxLength":40},"add":{"type":"object","properties":{"new":{"type":"array","items":{"type":"object","properties":{"machineId":{"type":"string","maxLength":160},"agent":{"type":"string","maxLength":64},"model":{"type":"string","maxLength":80},"effort":{"type":"string","maxLength":40},"tier":{"type":"string","maxLength":160},"workspace":{"type":"string","maxLength":1000},"role":{"type":"string","maxLength":400}},"additionalProperties":false,"required":["machineId","agent"]},"maxItems":8},"pick":{"type":"array","items":{"type":"string","maxLength":160},"maxItems":8}},"additionalProperties":false},"remove":{"type":"array","items":{"type":"string","maxLength":40},"maxItems":8},"retry":{"type":"array","items":{"type":"string","maxLength":40},"maxItems":8},"idempotencyKey":{"type":"string","maxLength":160},"confirmationToken":{"type":"string","maxLength":160}},"additionalProperties":false}`),
		groupToolDefinition(GroupSay, groupToolDescription("group.tool.say"), Mutating(), `{"type":"object","properties":{"groupId":{"type":"string","maxLength":40},"text":{"type":"string","maxLength":65536},"mentions":{"type":"array","items":{"type":"string","maxLength":160},"maxItems":8},"toAll":{"type":"boolean"},"idempotencyKey":{"type":"string","maxLength":160}},"additionalProperties":false,"required":["groupId","text"]}`),
		groupToolDefinition(GroupSetNickname, groupToolDescription("group.tool.set_nickname"), Mutating(), `{"type":"object","properties":{"groupId":{"type":"string","minLength":1,"maxLength":40},"nickname":{"type":"string","minLength":1,"maxLength":20}},"additionalProperties":false,"required":["groupId","nickname"]}`),
		groupToolDefinition(GroupPass, groupToolDescription("group.tool.pass"), Mutating(), `{"type":"object","properties":{"groupId":{"type":"string","maxLength":40}},"additionalProperties":false,"required":["groupId"]}`),
		groupToolDefinition(GroupReadMessages, "Read or search group messages. A search query shorter than two characters returns invalid_arguments.", ReadOnly(), `{"type":"object","properties":{"groupId":{"type":"string","maxLength":40},"fromSeq":{"type":"integer","minimum":0},"toSeq":{"type":"integer","minimum":0},"beforeSeq":{"type":"integer","minimum":0},"query":{"type":"string","maxLength":160},"memberId":{"type":"string","maxLength":40},"limit":{"type":"integer","minimum":0,"maximum":100}},"additionalProperties":false,"required":["groupId"]}`),
		groupToolDefinition(GroupListFiles, "List versioned group files by page.", ReadOnly(), `{"type":"object","properties":{"groupId":{"type":"string","maxLength":40},"after":{"type":"string","maxLength":300},"limit":{"type":"integer","minimum":0,"maximum":50}},"additionalProperties":false,"required":["groupId"]}`),
		groupToolDefinition(GroupReadFile, "Read one version of a group file, with a character offset and limit.", ReadOnly(), `{"type":"object","properties":{"groupId":{"type":"string","maxLength":40},"path":{"type":"string","maxLength":120},"version":{"type":"integer","minimum":0},"offset":{"type":"integer","minimum":0},"limit":{"type":"integer","minimum":0,"maximum":100000}},"additionalProperties":false,"required":["groupId","path"]}`),
		groupToolDefinition(GroupPutFile, "Write a version of a group Markdown file. Use expectedVersion to protect edits. System file paths are reserved.", Mutating(), `{"type":"object","properties":{"groupId":{"type":"string","maxLength":40},"path":{"type":"string","maxLength":120},"content":{"type":"string","maxLength":2097152},"expectedVersion":{"type":"integer","minimum":0},"idempotencyKey":{"type":"string","maxLength":160}},"additionalProperties":false,"required":["groupId","path","content"]}`),
		groupToolDefinition(GroupControl, "Pause, resume, nominate, adjust limits, or set moderator and invitation permissions for the group.", Mutating(), `{"type":"object","properties":{"groupId":{"type":"string","maxLength":40},"op":{"type":"string","enum":["pause","resume","nominate","set_rules","set_moderator","set_can_invite"]},"memberId":{"type":"string","maxLength":40},"allow":{"type":"boolean"},"maxChars":{"type":"integer","minimum":0,"maximum":2400},"maxRounds":{"type":"integer","minimum":0},"budgetUsd":{"type":"number","exclusiveMinimum":0}},"additionalProperties":false,"required":["groupId","op"]}`),
		groupToolDefinition(GroupStartTopic, "Open a topic after the previous topic has ended.", Mutating(), `{"type":"object","properties":{"groupId":{"type":"string","maxLength":40},"title":{"type":"string","maxLength":120},"maxRounds":{"type":"integer","minimum":0},"budgetUsd":{"type":"number","exclusiveMinimum":0}},"additionalProperties":false,"required":["groupId","title"]}`),
		groupToolDefinition(GroupEndTopic, "End discussion and ask a member or the group owner to write the minutes.", Mutating(), `{"type":"object","properties":{"groupId":{"type":"string","maxLength":40},"writer":{"type":"string","maxLength":8},"writerMemberId":{"type":"string","maxLength":40}},"additionalProperties":false,"required":["groupId"]}`),
		groupToolDefinition(GroupSubmitMinutes, groupToolDescription("group.tool.submit_minutes"), Mutating(), `{"type":"object","properties":{"groupId":{"type":"string","maxLength":40},"topicId":{"type":"string","maxLength":40},"markdown":{"type":"string","maxLength":2097152}},"additionalProperties":false,"required":["groupId","topicId","markdown"]}`),
		groupToolDefinition(GroupToActionDraft, "Create a session draft from the finalized minutes. Repeated calls return the same draft.", Mutating(), `{"type":"object","properties":{"groupId":{"type":"string","maxLength":40},"topicId":{"type":"string","maxLength":40},"codename":{"type":"string","maxLength":60}},"additionalProperties":false,"required":["groupId","topicId","codename"]}`),
		groupToolDefinition(GroupToProjectPlan, "Save finalized minutes as a versioned project plan.", Mutating(), `{"type":"object","properties":{"groupId":{"type":"string","maxLength":40},"topicId":{"type":"string","maxLength":40},"project":{"type":"string","maxLength":80},"title":{"type":"string","maxLength":120}},"additionalProperties":false,"required":["groupId","topicId","project","title"]}`),
		groupToolDefinition(GroupWait, "Wait for new group messages and group state changes for up to 50 seconds.", ReadOnly(), `{"type":"object","properties":{"groupId":{"type":"string","maxLength":40},"afterSeq":{"type":"integer","minimum":0},"timeoutSec":{"type":"integer","minimum":0,"maximum":50}},"additionalProperties":false,"required":["groupId"]}`),
	}
}

func groupToolDescription(key string) string {
	return agenttext.T(agenttext.EN, key, nil) + "\n" + agenttext.T(agenttext.ZH, key, nil)
}

func groupToolDefinition(name, description string, annotations *ToolAnnotations, schema string) Tool {
	var properties map[string]any
	if err := json.Unmarshal([]byte(schema), &properties); err != nil {
		panic(err)
	}
	return Tool{Name: name, Description: description, Annotations: annotations, InputSchema: properties}
}

func GroupToolForMethod(method string) string {
	switch method {
	case GroupCreate, GroupList, GroupGet, GroupUpdateMembers, GroupSay, GroupSetNickname, GroupPass, GroupReadMessages, GroupListFiles, GroupReadFile, GroupPutFile, GroupControl, GroupStartTopic, GroupEndTopic, GroupSubmitMinutes, GroupToActionDraft, GroupToProjectPlan, GroupWait, ListProjectPlans, ReadProjectPlan, SaveProjectPlan, GetObjectStorage:
		return method
	}
	return ""
}

func GroupToolReadOnly(name string) bool {
	switch name {
	case GroupList, GroupGet, GroupReadMessages, GroupListFiles, GroupReadFile, GroupWait, ListProjectPlans, ReadProjectPlan, GetObjectStorage:
		return true
	}
	return false
}
