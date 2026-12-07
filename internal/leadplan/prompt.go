package leadplan

// OutputInstructions distinguishes the schema definition from the JSON value to return.
// Vendors without native schema enforcement otherwise sometimes fill the schema's
// properties map and return the schema itself as their plan.
func OutputInstructions(schema string) string {
	return "\n只输出符合下列 JSON Schema 的一个 JSON 实例对象。" +
		"以下是约束定义，不是要照抄的输出模板：\n<json_schema>\n" + schema +
		"\n</json_schema>\n返回值直接以 Schema 规定的业务字段为顶层键，" +
		"不要把结果包在 schema、properties 或 structured_output 字段里，" +
		"不要输出 Schema 的 type、required、additionalProperties 等定义，" +
		"不要解释文字或 Markdown 代码围栏。\n"
}
