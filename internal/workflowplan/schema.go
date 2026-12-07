// Package workflowplan 是受控工作流行动里模型交回结构的 JSON Schema 原文。
//
// 🔴 严格形态：required 列全、additionalProperties=false、嵌套对象同样如此。codex 的严格模式
// 会检查 required 是否列出全部属性。相同的严格形态也适用于 Anthropic。
//
// relay 用它约束领队与执行体的输出；daemon 的真机门拿同一份去跑真 CLI。
package workflowplan

const taskItemSchema = `{
      "type": "object",
      "required": ["title", "kind", "files", "body", "verify", "checkpointAfter"],
      "additionalProperties": false,
      "properties": {
        "title": {"type": "string"},
        "kind": {"type": "string", "enum": ["code", "ui"]},
        "files": {"type": "array", "items": {"type": "string"}},
        "body": {"type": "string"},
        "verify": {"type": "array", "items": {"type": "string"}},
        "checkpointAfter": {"type": "boolean"}
      }
    }`

const PlanSchema = `{
  "type": "object",
  "required": ["title", "goal", "architecture", "globalConstraints", "reviewFocus", "tasks", "question"],
  "additionalProperties": false,
  "properties": {
    "title": {"type": "string"},
    "goal": {"type": "string"},
    "architecture": {"type": "string"},
    "globalConstraints": {"type": "array", "items": {"type": "string"}},
    "reviewFocus": {"type": "array", "items": {"type": "string"}},
    "tasks": {"type": "array", "items": ` + taskItemSchema + `},
    "question": {"type": "string"}
  }
}`

const ExecutorSchema = `{
  "type": "object",
  "required": ["status", "summary", "concerns", "report"],
  "additionalProperties": false,
  "properties": {
    "status": {"type": "string", "enum": ["DONE", "DONE_WITH_CONCERNS", "BLOCKED", "NEEDS_CONTEXT"]},
    "summary": {"type": "string"},
    "concerns": {"type": "string"},
    "report": {"type": "string"}
  }
}`

const CheckpointSchema = `{
  "type": "object",
  "required": ["decision", "notes", "question", "tasks", "globalConstraints"],
  "additionalProperties": false,
  "properties": {
    "decision": {"type": "string", "enum": ["continue", "revise", "redo", "ask_user", "abort"]},
    "notes": {"type": "string"},
    "question": {"type": "string"},
    "tasks": {"type": "array", "items": ` + taskItemSchema + `},
    "globalConstraints": {"type": "array", "items": {"type": "string"}}
  }
}`

const QASchema = `{
  "type": "object",
  "required": ["verdict", "summary", "findings", "fixTasks"],
  "additionalProperties": false,
  "properties": {
    "verdict": {"type": "string", "enum": ["pass", "fail"]},
    "summary": {"type": "string"},
    "findings": {"type": "array", "items": {"type": "string"}},
    "fixTasks": {"type": "array", "items": ` + taskItemSchema + `}
  }
}`
